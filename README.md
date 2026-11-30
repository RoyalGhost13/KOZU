# KOZU

This is a portable mpv configuration built around a Material 3 Expressive fork of uosc. It combines a user-friendly interface with shader and theme management, subtitle translation, watch-together, a small set of quality-of-life scripts and sane defaults.

![logo](./assets/kozu.png)

## Requirements

- Version 0.41+ standalone mpv build with Lua scripting and `vo=gpu-next` support, like the latest releases from [scoop](https://scoop.sh/#/apps?q=mpv), [shinchiro](https://github.com/shinchiro/mpv-winbuild-cmake) or your package manager.
- `yt-dlp` installed and configured on `PATH`. Running it requires having a javascript runtime and recent ffmpeg installed.
- The Poppins font is optional. KOZU uses it when installed and falls back to mpv's configured OSD/system font when it is unavailable.
- Go 1.21 or newer is required only when rebuilding the included KOZU worker programs.

## Installation

Clone this entire repo next to the executable, using mpv's portable layout:

   ```text
   mpv/
     mpv.exe
     portable_config/
       mpv.conf
       scripts/
       script-opts/
       shaders/
       fonts/
       ...
   ```

### Rebuild the Go workers

Worker executables are stored in the `tools/` directory. To rebuild them run:

```bash
cd tools/kozu-translate
go test ./...
go build -o kozu-translate.exe .
```

```bash
cd ../kozu-watch-together
go test ./...
go build -o kozu-watch-together.exe .
```

## Features

### Material 3 Expressive look

- M3E color roles, state layers, surfaces, shapes, and theme-aware textures.
- A default, high-contrast theme and multiple colorful presets to choose from.
- An easy way to create your own themes in `lib/themes.lua`.

### Playback and media controls

- Hardware-accelerated `gpu-next` rendering with D3D11 configuration.
- ICC/ICM color profile support, if configured system-wide.
- HDR support with automatic profile switching.

#### Subtitle, audio, video, playlist, chapter, edition, stream-quality, and file menus.

![main_menu](./assets/main_menu.png)

#### Easy shader preset management with preconfigured stacks

ArtCNN, Anime4K, AMD FSR and more. You can add other shaders in `lib/shaders.lua`

![shaders](./assets/shaders.png)

#### Display interpolation controls under Utils, including validated multiplier and target-FPS choices.

![interpolation](./assets/interpolation.png)

### KOZU smart features

- Live subtitle translation using `tools/kozu-translate` and the ability to download from [OpenSubtitles](https://www.opensubtitles.com/) directly from the player.
- Watch-Together rooms, host/client synchronization, media identity checks, and optional relay/file serving using `tools/kozu-watch-together`; Compatible with [Syncplay](https://syncplay.pl/), if you prefer it.

![watch_together](./assets/watch-together.png)

### Utility scripts

- **memo.lua:** recent-files history and navigation.
- **quack.lua:** temporary audio ducking.
- **reload.lua:** recovery from stalled online playback.
- **sponsorblock_minimal.lua:** SponsorBlock segment skipping.
- **thumbfast.lua:** thumbnail generation when seeking.
- **undoredo.lua:** playback-position undo and redo.

## Configuration

### Config file locations

- Main mpv options: `mpv.conf`.
- Keybinds: `input.conf` when present in your installation.
- uosc options: `script-opts/uosc.conf`.
- yt-dlp options: `yt-dlp.conf`.
- Other script settings: `script-opts/`.
- GLSL shaders: `shaders/`.

### Settings you may wish to change

`icc-profile-auto=yes` can cause gamma-related issues on some displays; Disable it in `mpv.conf` by setting it to `no`.

This profile uses Direct3D. Switch to Vulkan or OpenGL if you encounter playback issues.
If you have issues with YouTube videos on Linux try setting `hwdec` to `auto` or `auto-copy`.
nvdec and nvdec-copy are the newest, and recommended method to do hardware decoding on Nvidia GPUs.

```conf
gpu-api=d3d11              # auto, vulkan, d3d11, or opengl
hwdec=d3d11va,auto         # nvdec, vaapi, or d3d11va with auto as fallback
```

See more in the official [Docs](https://mpv.io/manual/stable/#options-hwdec)

## Privacy and network behavior

- KOZU does not need a network connection for local playback, themes, shaders, or native display interpolation.
- Online media and SponsorBlock use network services when those features are used.
- Translation may send subtitle text to its configured provider [MyMemory](https://mymemory.translated.net/), but can be turned off completely.

## Acknowledgements and Licenses

This project is assembled from mpv, uosc, community mpv scripts, bundled shader assets, and KOZU-authored Lua/Go integration.

| Component | Used for | License |
| --- | --- | --- |
| [mpv](https://github.com/mpv-player/mpv) | Playback engine, Lua API, GPU rendering, video/audio handling | [GPL-2](https://github.com/mpv-player/mpv/blob/master/LICENSE.GPL), [LGPL-2.1](https://github.com/mpv-player/mpv/blob/master/LICENSE.LGPL) |
| [uosc](https://github.com/tomasklaen/uosc) | Base UI, menu system, controls, ASS rendering helpers, internationalization | [LGPL-2.1](https://github.com/tomasklaen/uosc/blob/main/LICENSE.LGPL) |
| [Memo](https://github.com/po5/memo) | Recent-files history pattern | [GPL-3](https://github.com/po5/memo/blob/master/LICENSE) |
| [Quack](https://github.com/CounterPillow/mpv-quack) | Temporary audio ducking | [GPL-3](https://github.com/CounterPillow/mpv-quack/blob/master/LICENSE) |
| [Reload](https://github.com/4e6/mpv-reload) | Recovery from stalled online playback | [MIT](https://github.com/4e6/mpv-reload/blob/master/LICENSE) |
| [SponsorBlock-Minimal](https://codeberg.org/jouni/mpv_sponsorblock_minimal) | Sponsor segment data and category conventions | [GPL-3](https://codeberg.org/jouni/mpv_sponsorblock_minimal/src/branch/master/LICENSE); Uses the public [SponsorBlock API](https://wiki.sponsor.ajay.app/w/API_Docs) |
| [Thumbfast](https://github.com/po5/thumbfast) | Timeline thumbnails | [MPL-2](https://github.com/po5/thumbfast/blob/master/LICENSE) |
| [UndoRedo](https://github.com/Eisa01/mpv-scripts#undoredo) | Playback-position undo/redo | [BSD 2-Clause](https://github.com/Eisa01/mpv-scripts/blob/master/LICENSE) |
| [ArtCNN](https://github.com/Artoriuz/ArtCNN) | Heavy SISR model for animated content | [MIT](https://github.com/Artoriuz/ArtCNN/blob/main/LICENSE) |
| [Anime4K](https://github.com/bloc97/Anime4K) | Anime upscaling and restoration | [MIT](https://github.com/bloc97/Anime4K/blob/master/LICENSE) |
| [ACNet](https://github.com/TianZerL/ACNetGLSL) | Lightweight anime upscaler | [MIT](https://github.com/TianZerL/ACNetGLSL/blob/master/LICENSE) |
| [FSRCNNX](https://github.com/igv/FSRCNN-TensorFlow) | High quality prescaler for live-action content | [GPL-3](https://github.com/igv/FSRCNN-TensorFlow/blob/master/LICENSE), [MIT](https://github.com/igv/FSRCNN-TensorFlow/blob/master/LICENSE.MIT) |
| [FidelityFX](https://gist.github.com/agyild/82219c545228d70c5604f865ce0b0ce5) | AMD FFX FSR 2.0 | MIT |
| [Nvidia Image Scaling](https://gist.github.com/agyild/7e8951915b2bf24526a9343d951db214) | DLSS-like upscaler and sharpener | MIT |
| [SGSR v1](https://gist.github.com/agyild/7715b6b1f38427839d58f80884902cab) | Qualcomm Game Super Resolution | BSD-3-Clause |

Resources used as reference

- [Official mpv manual](https://mpv.io/manual/stable/)
- [Awesome mpv](https://github.com/stax76/awesome-mpv)
- [HongYue1/mpv-config](https://github.com/HongYue1/mpv-config)
