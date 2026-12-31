# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project Overview

Recognizer is a Linux voice-to-text input tool written in Go. Hold F9, speak, release, and transcribed text is pasted at cursor position. It uses TinyASR (offline), Deepgram or the OpenAI transcription API for speech recognition and PortAudio for audio capture.

## Build & Run Commands

- `make` — build and run (installs deps, compiles, launches)
- `make build` — compile binary only
- `make install` — run `go mod tidy`
- `scripts/install-tinyasr.sh [model]` — fetch the pinned TinyASR engine and model into `.tinyasr/` and build the helper
- `go test ./...` — Go tests; `TINYASR_TEST_WAV=<file.wav>` also runs the real model
- `cargo test --release --manifest-path tinyasr/Cargo.toml --target-dir .tinyasr/target` — helper tests
- `make clean` — remove binary and recorded WAV files from `.voices/`
- `go build -o recognizer recognizer.go` — manual build

## Configuration

The app loads `.env` from the executable's directory (not CWD). Required variables:
- `TRANSCRIBE_PROVIDER` — `tinyasr`, `deepgram` or `openai` (optional; empty means Deepgram when `DEEPGRAM_API_KEY` is set, otherwise OpenAI)
- `DEEPGRAM_API_KEY` — Deepgram API key (required for Deepgram)
- `DEEPGRAM_MODEL` — optional, defaults to `nova-3`
- `DEEPGRAM_LANGUAGE` — optional, defaults to `multi` (mixed languages); `ru` for Russian only
- `TINYASR_MODEL`, `TINYASR_LANGUAGE` — optional, default to `en-ru-uk` and `ru`; exactly one language
- `OPENAI_API_KEY` — OpenAI API key (required for OpenAI)
- `WHISPER_LANGUAGE` — language hint for Whisper (optional, e.g. `ru`)
- `WHISPER_PROMPT` — style hint passed to the model (optional; defaults to `DefaultPrompt`, which demands a verbatim transcript)
- `AUDIO_INPUT_DEVICE` — substring of the input device name or a USB ID such as `08bb:2902`, for cards with equal names (optional; empty means the system default input device, which is often not the microphone you actually speak into). The chosen device is logged at startup.

Copy `.env.example` to `.env` to get started.

## System Dependencies

Requires native libraries (must be installed before building):
```
sudo apt install portaudio19-dev libx11-dev libxtst-dev libxinerama-dev libxcursor-dev libxkbcommon-dev libxkbcommon-x11-dev
```

## Architecture

Single-file Go application (`recognizer.go`) with no internal packages, plus a small Rust helper for TinyASR (`tinyasr/`):

- **AudioRecorder struct** — manages PortAudio stream, writes PCM data to WAV files in `.voices/` directory. Uses goroutine with stop/done channels for recording loop. Records at the device's native sample rate through a buffered writer; `Input overflowed` is logged but does not abort the take.
- **transcribeAudio()** — dispatches to `TinyASR.Transcribe()`, `transcribeDeepgram()` (raw WAV POST) or `transcribeOpenAI()` (multipart POST), returns transcribed text.
- **TinyASR struct** — owns the helper process that keeps the model loaded; one WAV path per stdin line, one `OK <text>` / `ERR <reason>` line back. Restarted on the next take if it died or hung. A separate process because TinyASR is GPL and recognizer is MIT.
- **tinyasr/src/main.rs** — the helper: parses the WAV, resamples to 16 kHz, pads it with faint noise (without it short phrases are dropped; pure zeros work worse), runs the engine.
- **copyToClipboardAndPaste()** — saves current clipboard, writes text to clipboard, simulates Ctrl+V, then restores original clipboard.
- **replacePointerPhrases()** — substitutes Russian pointer phrases ("вот это", etc.) with current clipboard content. Checks case-insensitive, replaces in original/capitalized/uppercase forms.
- **playBeep()** — generates a synthesized xylophone sound (C6 note with harmonics and exponential decay) via PortAudio.
- **startMicIcon() / startSpinner()** — show a microphone while recording and a spinner while transcribing, in a click-through X11 overlay (`startIndicator()`, via `xgb`) that follows the mouse pointer; both return a stop function. Failures are only logged.
- **main()** — loads `.env`, initializes PortAudio, listens for F9 key events via `gohook`, orchestrates record→transcribe→paste flow.

## Key Dependencies

- `github.com/gordonklaus/portaudio` — audio I/O (record + beep playback)
- `github.com/robotn/gohook` — global keyboard hook (F9 key detection)
- `github.com/go-vgo/robotgo` — clipboard access and key simulation (Ctrl+V paste)
- `github.com/jezek/xgb` — X11 protocol client for the recording/loading icon overlay
- `github.com/joho/godotenv` — `.env` file loading

## Important Constants

F9 key rawcode is `65478`. Audio: 16-bit mono at the input device's native sample rate (`SampleRate` = 44100 is only used for the beep). API timeout: 30 seconds.

## Notes

- X11 only (no Wayland support)
- `autostart/recognizer.desktop` is an XFCE autostart entry
- WAV files are stored in `.voices/` next to the binary (created at runtime)
- `.env` is loaded relative to executable path, not working directory
