# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/).

## [Unreleased]

### Added
- Offline speech recognition with Telegram's TinyASR (`TRANSCRIBE_PROVIDER=tinyasr`, `TINYASR_MODEL`, `TINYASR_LANGUAGE`), installed by `scripts/install-tinyasr.sh`
- Deepgram speech recognition (`TRANSCRIBE_PROVIDER`, `DEEPGRAM_API_KEY`, `DEEPGRAM_MODEL`, `DEEPGRAM_LANGUAGE`); OpenAI remains available
- Multilingual README support (English, Russian, Ukrainian, Kazakh, Japanese, Chinese, Arabic)
- Configurable transcription language via `WHISPER_LANGUAGE` environment variable
- Verbatim transcription: `prompt` (overridable via `WHISPER_PROMPT`) and `temperature=0` are sent to the API so the model transcribes instead of paraphrasing
- LICENSE file (MIT)
- CHANGELOG.md
- Icon next to the mouse pointer: a microphone while recording, a loading spinner while speech is being recognized
- Input device selection via `AUDIO_INPUT_DEVICE` environment variable; the selected device is logged at startup
- Recording diagnostics: captured duration and peak level are logged after every take, and takes shorter than 0.1s are no longer sent to the API
- `AUDIO_INPUT_DEVICE` also accepts a USB ID (e.g. `08bb:2902`) to tell apart sound cards with equal names

### Changed
- Extracted magic numbers into named constants for better maintainability
- Renamed Go module from `keywatch` to `recognizer`
- Audio is recorded at the input device's native sample rate instead of a fixed 44100 Hz

### Fixed
- The app no longer hangs (F9 dead, one CPU core at 100%) when the USB microphone is reset while recording: a silent stream is reopened, and stopping never blocks on it
- An empty transcript is no longer pasted
- Recording silently produced near-empty WAV files: samples were written one `binary.Write` call at a time, which could not keep up with the stream and caused `Input overflowed`; PCM is now buffered
- An `Input overflowed` error no longer aborts the take — it is logged and recording continues
- Input stream is opened with explicit device parameters and a 200ms suggested latency, so PortAudio's ring buffer is large enough for one read block

## [1.0.0] - 2024

### Added
- Push-to-talk voice recording with F9 key
- OpenAI Whisper API integration for speech-to-text
- Automatic text insertion at cursor position via clipboard
- Clipboard content preservation and restoration
- Audio feedback (xylophone beep) on recording start/stop
- Pointer phrase substitution ("вот это", "вот эта", etc.) with clipboard content
- Trailing ellipsis removal from transcriptions
- Graceful shutdown on Ctrl+C
