// Command kozu-translate translates one subtitle cue per invocation.
//
// IPC contract (one-shot subprocess, Lua <-> Go):
//
//	Invoke: kozu-translate --text "cue" --source auto --target es
//	        --timeout 15 [--cache-dir DIR] [--cache-max 500] [--allow-remote]
//	Stdout: exactly one JSON object, always:
//	  success: {"ok":true,"text":"...","source":"en","target":"es","provider":"mymemory","cached":false}
//	  handled failure: {"ok":false,"error":"human message","code":"provider|timeout|optin|bad-request"}
//	Exit code: 0 on both cases above; non-zero only on worker crash
//	  (bad flags, cache dir unwritable). Lua treats non-zero as
//	  "worker unavailable" and keeps original subtitles.
//	Stdin fallback: if --text is empty, the cue is read from stdin.
//	Secrets: none. mymemory is keyless and free.
//
// Cache key: sha1(provider|source|target|text), JSON files,
// capped by --cache-max file count (oldest mtime evicted).
// The v2 key retires entries cached before garbled-match filtering.
package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type response struct {
	OK       bool   `json:"ok"`
	Text     string `json:"text,omitempty"`
	Source   string `json:"source,omitempty"`
	Target   string `json:"target,omitempty"`
	Provider string `json:"provider,omitempty"`
	Cached   bool   `json:"cached,omitempty"`
	Error    string `json:"error,omitempty"`
	Code     string `json:"code,omitempty"`
}

func fail(code, format string, args ...any) {
	out, _ := json.Marshal(response{OK: false, Error: fmt.Sprintf(format, args...), Code: code})
	fmt.Println(string(out))
	os.Exit(0)
}

func cacheKey(provider, source, target, text string) string {
	h := sha1.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s", provider, source, target, text)
	return hex.EncodeToString(h.Sum(nil))
}

func cacheGet(dir, key string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, key+".json"))
	if err != nil {
		return "", false
	}
	var entry struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &entry) != nil || entry.Text == "" {
		return "", false
	}
	return entry.Text, true
}

func cachePut(dir, key, text string, maximum int) {
	if maximum <= 0 || dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	raw, _ := json.Marshal(map[string]string{"text": text})
	_ = os.WriteFile(filepath.Join(dir, key+".json"), raw, 0o644)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= maximum {
		return
	}
	type named struct {
		name string
		mod  time.Time
	}
	var files []named
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, named{e.Name(), info.ModTime()})
	}
	for i := 0; i < len(files); i++ {
		for j := i + 1; j < len(files); j++ {
			if files[j].mod.Before(files[i].mod) {
				files[i], files[j] = files[j], files[i]
			}
		}
	}
	for _, f := range files[:len(files)-maximum] {
		_ = os.Remove(filepath.Join(dir, f.name))
	}
}

func defaultCacheDir() string {
	if dir, err := os.UserCacheDir(); err == nil && dir != "" {
		return filepath.Join(dir, "kozu-translate")
	}
	return ""
}

// garbledMatch spots corrupted crowdsourced entries: MyMemory TM rows
// sometimes carry broken diacritics ("diminea?a", "Vino -ncoace"). A '?'
// or ' -' glued between letters is never legitimate subtitle punctuation
// (real question marks end the sentence), so such candidates are skipped
// in favour of cleaner matches.
var garbledMatch = regexp.MustCompile(`[\p{L}]\?[\p{L}]|\s-[\p{L}]|DISTINCT LANGUAGES`)

// pickCleanMatch returns the top translation when it is clean (the common
// case, behaviour unchanged), otherwise the highest-quality match without
// corruption markers. Falls back to the top hit when every candidate is
// garbled, so output never gets worse than before.
func pickCleanMatch(top string, matches []struct {
	Segment     string      `json:"segment"`
	Translation string      `json:"translation"`
	Quality     json.Number `json:"quality"`
}) string {
	if top != "" && !garbledMatch.MatchString(top) {
		return top
	}
	best, bestQ := "", -1
	for _, m := range matches {
		if m.Translation == "" || garbledMatch.MatchString(m.Translation) {
			continue
		}
		if q, err := strconv.Atoi(string(m.Quality)); err == nil && q > bestQ {
			best, bestQ = m.Translation, q
		}
	}
	if best != "" {
		return best
	}
	return top
}

func translateMyMemory(client *http.Client, source, target, text string) (string, string, error) {
	pair := source + "|" + target
	if source == "auto" {
		pair = "autodetect|" + target
	}
	endpoint := "https://api.mymemory.translated.net/get?q=" +
		url.QueryEscape(text) + "&langpair=" + url.QueryEscape(pair)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, _ := http.NewRequest("GET", endpoint, nil)
		req.Header.Set("User-Agent", "kozu-translate/1.0")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("http %d", resp.StatusCode)
			continue
		}
		var data struct {
			ResponseData struct {
				TranslatedText string `json:"translatedText"`
			} `json:"responseData"`
			// shortcut: MyMemory is inconsistent here — success carries a
			// numeric status while errors carry a string ("403").
			// json.Number accepts both.
			ResponseStatus  json.Number `json:"responseStatus"`
			ResponseDetails string      `json:"responseDetails"`
			Matches         []struct {
				Segment     string `json:"segment"`
				Translation string `json:"translation"`
				// shortcut: quality arrives numeric here (74), unlike the
				// string responseStatus on errors. json.Number takes both.
				Quality json.Number `json:"quality"`
			} `json:"matches"`
		}
		if uerr := json.Unmarshal(body, &data); uerr != nil {
			lastErr = fmt.Errorf("bad provider response")
			continue
		}
		status, _ := strconv.Atoi(string(data.ResponseStatus))
		// shortcut: same-language pairs come back 403 with the cue
		// untranslated (empty text, or echoing the DISTINCT LANGUAGES
		// marker). The cue is already in the target language, so
		// identity is the correct result.
		if strings.Contains(data.ResponseData.TranslatedText, "DISTINCT LANGUAGES") ||
			strings.Contains(data.ResponseDetails, "DISTINCT LANGUAGES") {
			return text, "", nil
		}
		chosen := pickCleanMatch(data.ResponseData.TranslatedText, data.Matches)
		if chosen == "" {
			lastErr = fmt.Errorf("bad provider response")
			continue
		}
		// shortcut: MyMemory quota errors come back as 429 with text intact; surface as provider error.
		if status == 429 {
			return "", "provider", fmt.Errorf("MyMemory quota exceeded, try again later")
		}
		if status != 200 {
			lastErr = fmt.Errorf("MyMemory error: %s", data.ResponseDetails)
			continue
		}
		return chosen, "", nil
	}
	return "", "provider", lastErr
}

func main() {
	text := flag.String("text", "", "subtitle cue text to translate (stdin fallback)")
	source := flag.String("source", "auto", "source language code or auto")
	target := flag.String("target", "en", "target language code")
	timeout := flag.Int("timeout", 15, "per-request timeout in seconds")
	cacheDir := flag.String("cache-dir", "", "translation cache directory (empty disables disk cache)")
	cacheMax := flag.Int("cache-max", 500, "max cached entries")
	allowRemote := flag.Bool("allow-remote", false, "opt in to sending cue text to a remote provider")
	flag.Parse()

	cue := strings.TrimSpace(*text)
	if cue == "" {
		stdin, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
		cue = strings.TrimSpace(string(stdin))
	}
	*target = strings.TrimSpace(*target)
	if cue == "" {
		fail("bad-request", "empty cue text")
	}
	if *target == "" || *target == "auto" {
		fail("bad-request", "target language must be explicit")
	}
	if !*allowRemote {
		fail("optin", "remote translation needs --allow-remote (cue text leaves the machine)")
	}

	if *cacheDir == "" {
		*cacheDir = defaultCacheDir()
	}
	key := cacheKey("mymemory-v2", *source, *target, cue)
	if *cacheDir != "" {
		if hit, ok := cacheGet(*cacheDir, key); ok {
			out, _ := json.Marshal(response{OK: true, Text: hit, Source: *source,
				Target: *target, Provider: "mymemory", Cached: true})
			fmt.Println(string(out))
			return
		}
	}

	if *timeout <= 0 || *timeout > 120 {
		*timeout = 15
	}
	timeoutDur := time.Duration(*timeout) * time.Second
	client := &http.Client{Timeout: timeoutDur}

	translated, code, err := translateMyMemory(client, *source, *target, cue)
	if err != nil {
		if strings.Contains(err.Error(), "Client.Timeout") || os.IsTimeout(err) {
			fail("timeout", "translation timed out: %v", err)
		}
		if code == "" {
			code = "provider"
		}
		fail(code, "%v", err)
	}

	if *cacheDir != "" {
		cachePut(*cacheDir, key, translated, *cacheMax)
	}
	out, _ := json.Marshal(response{OK: true, Text: translated, Source: *source,
		Target: *target, Provider: "mymemory"})
	fmt.Println(string(out))
}
