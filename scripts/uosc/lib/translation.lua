--[[ Live subtitle translation. Owns menu construction, cue
-- state, async worker requests, and an owned ASS overlay for the
-- translated cue. The original track is never touched: `both` leaves
-- `sub-visibility` alone, `instead` hides it while enabled and restores
-- it on disable. Rendering path: overlay, not a generated sub track --
-- verified mpv exposes sub-text/sub-start/sub-end + secondary-sid, but a
-- generated track needs remove/add per cue (flicker, lost timing on seek)
-- while the overlay follows the sub-text observer exactly. ]]

translation_options = {
	worker = '',
	allow_remote = 'no', source = 'auto', target = 'es',
	timeout = 15, cache_size = 200, show_mode = 'both',
	text_size = 'medium',
}
opt.read_options(translation_options, 'kozu-translation')
translation_options.timeout = math.min(120, math.max(1, tonumber(translation_options.timeout) or 15))
translation_options.cache_size = math.min(2000, math.max(0, tonumber(translation_options.cache_size) or 200))
if translation_options.text_size ~= 'small' and translation_options.text_size ~= 'large' then
	translation_options.text_size = 'medium'
end

translation_languages = {'en', 'es', 'fr', 'de', 'ro', 'ja', 'zh-CN', 'pt', 'it', 'ar', 'hi'}

translation = {
	enabled = false, target = translation_options.target, source = translation_options.source,
	show_mode = translation_options.show_mode, text_size = translation_options.text_size,
	file_id = nil, sid = nil, cue_key = nil,
	seq = 0, cache = {}, cache_order = {}, worker_status = 'unknown', status_hint = '',
	pending_abort = nil, saved_visibility = nil, overlay = nil,
}

function translation_cache_key(source, target, provider, text)
	return source .. '|' .. target .. '|' .. provider .. '|' .. text
end

function translation_cache_get(key)
	return translation.cache[key]
end

function translation_cache_put(key, value)
	if translation.cache[key] then return end
	translation.cache[key] = value
	translation.cache_order[#translation.cache_order + 1] = key
	local max = translation_options.cache_size
	while max >= 0 and #translation.cache_order > max do
		translation.cache[table.remove(translation.cache_order, 1)] = nil
	end
end

function translation_discover_worker()
	if translation_options.worker ~= '' then return translation_options.worker end
	for _, rel in ipairs({'tools/kozu-translate.exe', 'tools/kozu-translate/kozu-translate.exe'}) do
		local expanded = mp.command_native({'expand-path', '~~/' .. rel})
		if expanded and utils.file_info(expanded) then return expanded end
	end
	return 'kozu-translate'
end

function translation_worker_available()
	local worker = translation_discover_worker()
	if worker == 'kozu-translate' and translation_options.worker == '' then
		local probed = mp.command_native({
			name = 'subprocess', args = {worker, '--text', 'ping', '--target', 'en'},
			capture_stdout = true, capture_stderr = true, playback_only = false,
		})
		return probed ~= nil and probed.status == 0
	end
	return utils.file_info(worker) ~= nil
end

function translation_set_status(status, hint)
	translation.worker_status = status
	translation.status_hint = hint or ''
end

function translation_state_path()
	local expanded = mp.command_native({'expand-path', '~~/kozu-translation-state.json'})
	return expanded ~= '' and expanded or nil
end

function translation_save_state()
	local path = translation_state_path()
	if not path then return end
	pcall(function()
		local f = io.open(path, 'w')
		if not f then return end
		f:write(utils.format_json({
			enabled = translation.enabled, target = translation.target,
			source = translation.source, show_mode = translation.show_mode,
			text_size = translation.text_size,
		}))
		f:close()
	end)
end

function translation_load_state()
	local path = translation_state_path()
	if not path then return end
	local f = io.open(path, 'r')
	if not f then return end
	local raw = f:read('*a')
	f:close()
	local data = raw and utils.parse_json(raw)
	if type(data) ~= 'table' then return end
	if itable_index_of(translation_languages, data.target) then translation.target = data.target end
	if data.source == 'auto' or itable_index_of(translation_languages, data.source) then
		translation.source = data.source
	end
	if data.show_mode == 'both' or data.show_mode == 'instead' then translation.show_mode = data.show_mode end
	if translation_font_sizes[data.text_size] then translation.text_size = data.text_size end
	if type(data.enabled) == 'boolean' then translation.enabled = data.enabled end
end

-- Rows for the Target/Source submenus. Values '{t:<lang>}' / '{s:<lang>}'
-- are parsed back in open_translation_menu; the current choice is marked.
function translation_language_items(selected, prefix, include_auto)
	local rows = {}
	local function row(code)
		rows[#rows + 1] = {
			title = code, value = prefix .. code .. '}',
			active = code == selected or nil,
		}
	end
	if include_auto then row('auto') end
	for _, lang in ipairs(translation_languages) do row(lang) end
	return rows
end

function translation_refresh_current_cue()
	if translation.enabled then translation_on_cue_change('sub-text', mp.get_property('sub-text')) end
end

function translation_strip_tags(text)
	text = text:gsub('{\\[^}]*}', ''):gsub('{[^}]*}', ''):gsub('<[^>]*>', '')
	return trim(text)
end

translation_font_sizes = {small = 36, medium = 42, large = 72}

translation_box_measure = nil
translation_baseline_cache = {}

-- Baseline (visible ink bottom) for Latin lines at this size/tags.
-- compute_bounds always spans the full line box down to the descent metric,
-- so without trimming every line would keep ~0.09em of dead space below
-- the baseline. Probing 'E' gives the baseline using the real renderer;
-- every Latin line is trimmed to it, keeping multi-line advances tight.
-- (descender tails fit inside the bottom padding: 0.09em < pad 0.167em).
-- Only lines in scripts without a Latin-style baseline (Hebrew, Arabic,
-- Thai, Indic, CJK, ...) keep the full measured box: trimming to the
-- Latin baseline would cut through those glyphs.
function translation_baseline_bottom(size, font_tags)
	local key = (font_tags or '') .. '|' .. tostring(size)
	if translation_baseline_cache[key] == nil then
		local r = translation_measure_line('E', size, font_tags)
		translation_baseline_cache[key] = (r and r.y1) or false
	end
	return translation_baseline_cache[key] or nil
end

-- True when the line keeps the full measured box: any codepoint at/above
-- U+0590 (Hebrew, Arabic, Thai, Indic, CJK, ...). Latin, Greek, Cyrillic
-- and Armenian trim, diacritics included (French é, Romanian ș/ț...); the
-- comma-below of ș/ț rests in the bottom padding like a descender.
-- Zero-width characters (the FEFF ass escaping leaves behind, 200B-200D)
-- never force the full box.
function translation_line_full_box(line)
	local i, n = 1, #line
	while i <= n do
		local b = line:byte(i)
		local cp, len = b, 1
		if b >= 240 then
			cp = (b - 240) * 262144 + ((line:byte(i + 1) or 128) - 128) * 4096
				+ ((line:byte(i + 2) or 128) - 128) * 64 + ((line:byte(i + 3) or 128) - 128)
			len = 4
		elseif b >= 224 then
			cp = (b - 224) * 4096 + ((line:byte(i + 1) or 128) - 128) * 64 + ((line:byte(i + 2) or 128) - 128)
			len = 3
		elseif b >= 192 then
			cp = (b - 192) * 64 + ((line:byte(i + 1) or 128) - 128)
			len = 2
		end
		if cp ~= 0xFEFF and (cp < 0x200B or cp > 0x200D) and cp >= 0x590 then return true end
		i = i + len
	end
	return false
end

-- Measures one cue line in overlay space (same font/size/border as display).
-- Returns the tight ink rect (x0, y0, x1, y1, relative to the line-box
-- origin at pos) or nil when the renderer gives no bounds.
function translation_measure_line(line, size, font_tags)
	if not translation_box_measure then
		translation_box_measure = mp.create_osd_overlay('ass-events')
		translation_box_measure.compute_bounds = true
		translation_box_measure.hidden = true
		translation_box_measure.res_x, translation_box_measure.res_y = 1280, 720
	end
	translation_box_measure.data = '{\\an7\\pos(0,0)\\bord2' .. (font_tags or '') .. '\\fs' .. size .. '}' .. line
	local res = translation_box_measure:update()
	if not res or not res.x0 or not res.x1 or res.x1 <= res.x0 then return nil end
	return res
end

function translation_show_overlay(text)
	if not translation.overlay then
		translation.overlay = mp.create_osd_overlay('ass-events')
		translation.overlay.res_x, translation.overlay.res_y = 1280, 720
	end
	-- Fill/border/shadow follow the active uosc theme (config.color is
	-- BBGGRR hex); fall back to white-on-black when config is unavailable
	-- (tests). Readability comes from the outline plus a theme-colored
	-- shadow, no backdrop box.
	local colors = config and config.color or {}
	local fill = colors.on_surface or 'ffffff'
	local border = colors.surface or '000000'
	local shadow = colors.surface or '000000'
	local size, font_tags = translation_font_sizes[translation.text_size] or translation_font_sizes.medium, ''
	-- Same typeface/size treatment as menu text (ass:txt): the default UI
	-- font at its calibrated size, measured and drawn in that font. But no
	-- font_shift nudge: menus nudge Poppins back onto the OSD font's ink
	-- placement in a shared layout, while these lines are placed from
	-- their own measured ink, so any nudge only de-centers them (verified
	-- by render comparison: nudged variants sit visibly high/low).
	if config then
		if config.font then font_tags = '\\fn' .. config.font end
		if config.font_size_factor and config.font_size_factor ~= 1 then
			size = size * config.font_size_factor
		end
	end
	local cx, bottom = 640, 620
	local escaped = ass_escape(text)
	-- One text event per line, bottom-anchored above the seekbar.
	-- Normalize real newlines too: split must see every line break even if
	-- a future ass_escape ever leaves raw \n in place.
	local lines = {}
	for line in (escaped:gsub('\r?\n', '\\N') .. '\\N'):gmatch('(.-)\\N') do
		-- ass_escape puts a FEFF in front of every \N: after the split it
		-- sits at the end of each line, where some fonts draw it as a
		-- visible box. Strip only the trailing one: a FEFF after a
		-- backslash is load-bearing (it stops ASS parsing \x as overrides).
		lines[#lines + 1] = line:gsub('\239\187\191$', '')
	end
	-- Lines with no visible glyphs (empty, spaces, ASS tags only) are
	-- dropped: measured spaces have advance width, so they would get a
	-- full line advance of nothing but gap.
	local function visible(line)
		-- \h is a hard space (ass_escape turns leading spaces into it):
		-- without stripping, a spaces-only line measures with advance
		-- width and takes a full line advance of nothing.
		return line:gsub('{[^}]*}', ''):gsub('\\h', ''):find('%S') ~= nil
	end
	local pad = round(size / 12)
	-- No fixed gap: each line's advance ends where its own ink (plus
	-- descender overhang, when larger than the padding) ends, so lines
	-- sit as close as their glyphs allow.
	local rects = {}
	for i, line in ipairs(lines) do
		rects[i] = visible(line) and translation_measure_line(line, size, font_tags) or nil
	end
	-- Visible bottom per line: every Latin-script line is trimmed to the
	-- baseline probe; only lines in scripts without a Latin-style baseline
	-- keep the full measured box. Trimming keeps the line advance tight,
	-- with no dead descent space between lines. A trimmed line's bottom
	-- clearance is its descender overhang when that exceeds the padding,
	-- so tails never touch the line above while plain lines pack tightly.
	local base_y1 = translation_baseline_bottom(size, font_tags)
	local events = {}
	local y_bottom = bottom
	for i = #lines, 1, -1 do
		if visible(lines[i]) then
			local r = rects[i]
			local iw = r and (r.x1 - r.x0) or 0
			local y1 = r and r.y1 or nil
			local over = 0
			if r and y1 and base_y1 and base_y1 > r.y0 and not translation_line_full_box(lines[i]) then
				over = math.max(0, y1 - math.min(y1, base_y1))
				y1 = math.min(y1, base_y1)
			end
			local ih = (r and y1 and r.y0) and (y1 - r.y0) or math.ceil(size * 1.25)
			if not ih or ih <= 0 then ih = math.ceil(size * 1.25) end
			local total = ih + pad + math.max(pad, over)
			local y_top = y_bottom - total
			if r and iw > 0 then
				-- Place the line by its visible ink: center the ink on cx
				-- and drop its top pad below the advance top. Readability
				-- comes from the outline plus a theme-colored shadow.
				local ox = round(cx - (r.x0 + r.x1) / 2)
				local oy = round(y_top + pad - r.y0)
				events[#events + 1] = '{\\an7\\pos(' .. ox .. ',' .. oy .. ')\\bord2\\shad2' .. font_tags .. '\\fs' .. size
					.. '\\1c&H' .. fill .. '&\\3c&H' .. border .. '&\\4c&H' .. shadow .. '&}' .. lines[i]
			else
				-- Text renders even when measuring fails.
				events[#events + 1] = '{\\an8\\pos(' .. cx .. ',' .. round(y_top) .. ')\\bord2\\shad2' .. font_tags .. '\\fs' .. size
					.. '\\1c&H' .. fill .. '&\\3c&H' .. border .. '&\\4c&H' .. shadow .. '&}' .. lines[i]
			end
			y_bottom = y_top
		end
	end
	translation.overlay.data = table.concat(events, '\n')
	translation.overlay:update()
end

function translation_hide_overlay()
	if translation.overlay then
		translation.overlay.data = ''
		translation.overlay:update()
		translation.overlay:remove()
		translation.overlay = nil
	end
end

function translation_hide_original()
	if mp.get_property_native('sub-visibility') ~= false then
		mp.set_property_native('sub-visibility', false)
	end
end

function translation_apply_show_mode()
	if translation.show_mode == 'instead' and translation.enabled then
		if translation.saved_visibility == nil then
			translation.saved_visibility = mp.get_property_native('sub-visibility')
		end
		translation_hide_original()
	elseif translation.saved_visibility ~= nil then
		mp.set_property_native('sub-visibility', translation.saved_visibility)
		translation.saved_visibility = nil
	end
end

function translation_reset(reason)
	translation.seq = translation.seq + 1
	if translation.pending_abort then
		translation.pending_abort()
		translation.pending_abort = nil
	end
	translation.cue_key = nil
	translation_hide_overlay()
	if reason == 'file' then
		translation.file_id = mp.get_property_native('path')
		translation.sid = mp.get_property_native('sid')
	end
end

function translation_request(text)
	local clean = translation_strip_tags(text or '')
	if clean == '' then
		translation.seq = translation.seq + 1
		translation.cue_key = nil
		translation_hide_overlay()
		return
	end
	local provider = 'mymemory'
	if translation_options.allow_remote ~= 'yes' then
		translation_set_status('optin', t('Remote translation is off (allow_remote=yes opts in).'))
		translation_hide_overlay()
		return
	end
	if translation.source ~= 'auto' and translation.source == translation.target then
		-- Same-language pair: MyMemory rejects these, and the cue is
		-- already in the target language, so show it untranslated.
		translation.seq = translation.seq + 1
		if translation.pending_abort then
			translation.pending_abort()
			translation.pending_abort = nil
		end
		local key = translation_cache_key(translation.source, translation.target, provider, clean)
		translation_cache_put(key, clean)
		translation.cue_key = translation.sid .. '|' .. clean
		translation_set_status('ok', '')
		translation_show_overlay(clean)
		return
	end
	if not translation_worker_available() then
		translation_set_status('missing', t('Worker not found. Build tools/kozu-translate.'))
		translation_hide_overlay()
		return
	end
	local key = translation_cache_key(translation.source, translation.target, provider, clean)
	local hit = translation_cache_get(key)
	translation.cue_key = translation.sid .. '|' .. clean
	if hit then
		translation_set_status('ok', '')
		translation_show_overlay(hit)
		return
	end
	translation.seq = translation.seq + 1
	local my_seq = translation.seq
	local my_key = translation.cue_key
	if translation.pending_abort then
		translation.pending_abort()
		translation.pending_abort = nil
	end
	translation_set_status('pending', t('Translating…'))
	local args = {
		translation_discover_worker(), '--text', clean, '--source', translation.source,
		'--target', translation.target,
		'--timeout', tostring(translation_options.timeout),
	}
	if translation_options.allow_remote == 'yes' then args[#args + 1] = '--allow-remote' end
	local handle = mp.command_native_async({
		name = 'subprocess', args = args,
		capture_stdout = true, capture_stderr = true, playback_only = false,
	}, function(success, result)
		translation.pending_abort = nil
		if my_seq ~= translation.seq or translation.cue_key ~= my_key or not translation.enabled then return end
		if not success or not result or result.status ~= 0 then
			translation_set_status('unavailable', t('Worker failed, will retry on next cue.'))
			return
		end
		local data = utils.parse_json(result.stdout or '')
		if not data then
			translation_set_status('error', t('Bad worker response.'))
			return
		end
		if not data.ok then
			translation_set_status(data.code == 'optin' and 'optin' or 'error', tostring(data.error or ''))
			return
		end
		-- Late response for a cue mpv already left must never paint the new cue.
		if mp.get_property('sub-text') ~= text then return end
		translation_cache_put(key, data.text)
		translation_set_status('ok', '')
		translation_show_overlay(data.text)
	end)
	translation.pending_abort = function()
		pcall(function() mp.abort_async_command(handle) end)
	end
end

function translation_on_cue_change(_, text)
	if not translation.enabled then return end
	if text == nil or text == '' then
		translation.seq = translation.seq + 1
		translation.cue_key = nil
		translation_hide_overlay()
		return
	end
	translation_request(text)
end

function translation_set_enabled(on)
	translation.enabled = on and true or false
	translation_apply_show_mode()
	translation_save_state()
	if not translation.enabled then
		translation_reset()
		translation_set_status('ok', '')
	else
		translation_set_status('pending', '')
		translation_on_cue_change('sub-text', mp.get_property('sub-text'))
	end
end

function translation_clear_cache()
	translation.cache, translation.cache_order = {}, {}
	mp.commandv('show-text', t('Translation cache cleared'), 2000)
end

function serialize_translation_menu_items()
	local items = {}
	items[#items + 1] = {
		title = translation.enabled and t('Disable translation') or t('Enable translation'),
		hint = translation.enabled and t('on') or t('off'),
		value = '{toggle}', keep_open = true, active = translation.enabled or nil,
	}
	items[#items + 1] = {
		title = t('Target language') .. ': ' .. translation.target, hint = t('choose'),
		items = translation_language_items(translation.target, '{t:', false),
	}
	items[#items + 1] = {
		title = t('Source') .. ': ' .. translation.source, hint = t('auto or explicit'),
		items = translation_language_items(translation.source, '{s:', true),
	}
	local mode_hint = translation.show_mode == 'instead' and t('hide original') or t('keep original')
	items[#items + 1] = {
		title = t('Show mode') .. ': ' .. translation.show_mode, hint = mode_hint,
		value = '{mode}', keep_open = true,
	}
	items[#items + 1] = {
		title = t('Text size') .. ': ' .. translation.text_size, hint = t('subtitle size'),
		value = '{size}', keep_open = true,
	}
	items[#items + 1] = {title = t('Clear cache'), hint = tostring(#translation.cache_order), value = '{clear}'}
	local status_titles = {
		ok = t('Status: ready'), pending = t('Status: working…'), missing = t('Status: worker missing'),
		optin = t('Status: remote opt-in needed'), unavailable = t('Status: worker failed'),
		error = t('Status: error'),
	}
	local status = status_titles[translation.worker_status] or t('Status: idle')
	if translation.status_hint ~= '' then status = status .. ' — ' .. translation.status_hint end
	items[#items + 1] = {title = status, selectable = false, muted = true, italic = true}
	return items
end

function open_translation_menu()
	if Menu:is_open('translation') then
		Menu:close()
		return
	end
	local menu
	local function refresh()
		if menu and menu:is_alive() then menu:update_items(serialize_translation_menu_items()) end
	end
	menu = Menu:open({type = 'translation', title = t('Translation'), items = serialize_translation_menu_items()},
		function(event)
			if event.type ~= 'activate' then return end
			local value = type(event.value) == 'string' and event.value or ''
			local picked_target = value:match('^%{t:(.-)%}$')
			local picked_source = value:match('^%{s:(.-)%}$')
			if value == '{toggle}' then
				translation_set_enabled(not translation.enabled)
			elseif picked_target and itable_index_of(translation_languages, picked_target) then
				translation.target = picked_target
				translation_save_state()
				translation_refresh_current_cue()
			elseif picked_source and (picked_source == 'auto'
				or itable_index_of(translation_languages, picked_source)) then
				translation.source = picked_source
				translation_save_state()
				translation_refresh_current_cue()
			elseif value == '{mode}' then
				translation.show_mode = translation.show_mode == 'both' and 'instead' or 'both'
				translation_apply_show_mode()
				translation_save_state()
			elseif event.value == '{size}' then
				translation.text_size = translation.text_size == 'small' and 'medium'
					or translation.text_size == 'medium' and 'large' or 'small'
				translation_save_state()
				translation_refresh_current_cue()
			elseif event.value == '{clear}' then
				translation_clear_cache()
			end
			refresh()
		end)
end

function init_translation()
	translation_load_state()
	mp.observe_property('sub-text', 'string', translation_on_cue_change)
	mp.observe_property('sid', 'native', function()
		translation.sid = mp.get_property_native('sid')
		translation_reset()
		if translation.enabled then
			-- Switching tracks can resurrect sub-visibility; re-hide.
			translation_apply_show_mode()
			translation_on_cue_change('sub-text', mp.get_property('sub-text'))
		end
	end)
	-- Belt and suspenders for the above: whatever flips sub-visibility back
	-- on (track switch, another script), force it off while instead-mode
	-- holds. Only ever sets false on a true event, so it cannot loop, and
	-- disable/mode-switch paths run with enabled=false or mode=both.
	mp.observe_property('sub-visibility', 'bool', function(_, visible)
		if translation.enabled and translation.show_mode == 'instead' and visible then
			translation_hide_original()
		end
	end)
	mp.register_event('file-loaded', function()
		translation.file_id = mp.get_property_native('path')
		translation.sid = mp.get_property_native('sid')
		translation_reset()
	end)
	mp.register_event('end-file', function() translation_reset() end)
	mp.register_event('shutdown', function()
		if translation.pending_abort then translation.pending_abort() end
		translation_apply_show_mode()
	end)
	translation.file_id = mp.get_property_native('path')
	translation.sid = mp.get_property_native('sid')
	if translation.enabled then translation_set_enabled(true) end
end
