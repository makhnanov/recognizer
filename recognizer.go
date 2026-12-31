package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-vgo/robotgo"
	"github.com/gordonklaus/portaudio"
	"github.com/jezek/xgb"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/xproto"
	"github.com/joho/godotenv"
	hook "github.com/robotn/gohook"
)

const (
	SampleRate      = 44100
	BitsPerSample   = 16
	NumChannels     = 1
	InputBufferSize = 1024
	InputLatency    = 200 * time.Millisecond
	BeepBufferSize  = 512

	// A USB microphone may be reset by the kernel while the stream is open;
	// no samples for this long means the stream is dead and must be reopened
	InputStallTimeout = 700 * time.Millisecond
	InputPollInterval = 5 * time.Millisecond
	InputCloseTimeout = time.Second
	InputReopenDelay  = 200 * time.Millisecond // the device is busy while it resets
	InputMaxReopens   = 10                     // in a row, without any samples in between

	// Whisper rejects anything shorter than ~0.1s as a corrupted file
	MinRecordSeconds = 0.1
	BeepDuration    = 0.25
	BeepFrequency   = 1046.50 // C6 note
	F9KeyCode       = 65478
	APITimeout      = 30 * time.Second

	// Icon shown next to the mouse pointer: microphone, then loading spinner
	IndicatorSize    = 24   // window side, px
	IndicatorOutline = 1.25 // black outline width, px
	IndicatorOffsetX = 7    // gap to the right of the pointer hotspot, px
	IndicatorOffsetY = 3    // gap above the pointer hotspot, px
	IndicatorBelow   = 24   // gap below the hotspot when there is no room above, px
	IndicatorTick    = 16 * time.Millisecond

	SpinnerRadius    = 8.0
	SpinnerThickness = 3.0
	SpinnerArc       = 0.7 // visible part of the ring, in revolutions
	SpinnerFrames    = 48 // frames per revolution

	// gpt-4o-transcribe is an LLM and tends to clean up speech instead of
	// transcribing it, so it is told explicitly to stay verbatim
	DefaultPrompt = "Transcribe the audio verbatim, word for word. Do not paraphrase, rephrase, summarize, translate or fix grammar. Keep filler words, repetitions and slang exactly as spoken."
)

var (
	OPENAI_API_KEY   string
	WHISPER_MODEL    string
	WHISPER_LANGUAGE string
	WHISPER_PROMPT   string

	TRANSCRIBE_PROVIDER string
	DEEPGRAM_API_KEY    string
	DEEPGRAM_MODEL      string
	DEEPGRAM_LANGUAGE   string

	tinyASR *TinyASR
)

const (
	ProviderOpenAI   = "openai"
	ProviderDeepgram = "deepgram"
	ProviderTinyASR  = "tinyasr"

	// Measured on an 18-core CPU: more threads make short takes slower
	TinyASRMaxThreads = 4
)

type WhisperResponse struct {
	Text string `json:"text"`
}

type DeepgramResponse struct {
	Results struct {
		Channels []struct {
			Alternatives []struct {
				Transcript string `json:"transcript"`
			} `json:"alternatives"`
		} `json:"channels"`
	} `json:"results"`
}

// inputStream is the part of portaudio.Stream the recorder needs
type inputStream interface {
	AvailableToRead() (int, error)
	Read() error
	Abort() error
	Close() error
}

type AudioRecorder struct {
	device      *portaudio.DeviceInfo
	sampleRate  int
	openStream  func() (inputStream, error) // opens and starts the stream
	stream      inputStream
	outputFile  *os.File
	writer      *bufio.Writer
	recording   bool
	mutex       sync.Mutex
	inputBuffer []float32
	stopChan    chan struct{}
	doneChan    chan struct{}
	dataSize    int
	peak        float32
}

// WAV header writer
func writeWavHeader(f *os.File, dataSize, sampleRate int) error {
	byteRate := sampleRate * NumChannels * BitsPerSample / 8
	blockAlign := NumChannels * BitsPerSample / 8
	chunkSize := 36 + dataSize

	f.Seek(0, 0)
	f.Write([]byte("RIFF"))
	binary.Write(f, binary.LittleEndian, uint32(chunkSize))
	f.Write([]byte("WAVE"))

	f.Write([]byte("fmt "))
	binary.Write(f, binary.LittleEndian, uint32(16))
	binary.Write(f, binary.LittleEndian, uint16(1))
	binary.Write(f, binary.LittleEndian, uint16(NumChannels))
	binary.Write(f, binary.LittleEndian, uint32(sampleRate))
	binary.Write(f, binary.LittleEndian, uint32(byteRate))
	binary.Write(f, binary.LittleEndian, uint16(blockAlign))
	binary.Write(f, binary.LittleEndian, uint16(BitsPerSample))

	f.Write([]byte("data"))
	binary.Write(f, binary.LittleEndian, uint32(dataSize))

	return nil
}

// NewAudioRecorder picks the input device and records at its native sample
// rate — resampling through the ALSA/Pulse plugin only invites overflows
func NewAudioRecorder(device *portaudio.DeviceInfo) *AudioRecorder {
	ar := &AudioRecorder{
		device:      device,
		sampleRate:  int(device.DefaultSampleRate),
		inputBuffer: make([]float32, InputBufferSize),
	}
	ar.openStream = ar.openDeviceStream
	return ar
}

func (ar *AudioRecorder) openDeviceStream() (inputStream, error) {
	// A generous suggested latency sizes PortAudio's ring buffer well above one
	// read block, otherwise every read races the device and overflows
	latency := ar.device.DefaultHighInputLatency
	if latency < InputLatency {
		latency = InputLatency
	}

	stream, err := portaudio.OpenStream(portaudio.StreamParameters{
		Input: portaudio.StreamDeviceParameters{
			Device:   ar.device,
			Channels: NumChannels,
			Latency:  latency,
		},
		SampleRate:      float64(ar.sampleRate),
		FramesPerBuffer: len(ar.inputBuffer),
	}, ar.inputBuffer)
	if err != nil {
		return nil, err
	}
	if err := stream.Start(); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

// closeStream drops the current stream. Closing a dead device may block inside
// PortAudio, so it is given limited time and then left behind
func (ar *AudioRecorder) closeStream() {
	if ar.stream == nil {
		return
	}
	stream := ar.stream
	ar.stream = nil

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		stream.Abort()
		stream.Close()
	}()
	select {
	case <-closed:
	case <-time.After(InputCloseTimeout):
		log.Print("input stream did not close in time, leaving it behind")
	}
}

var (
	usbIDPattern  = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{4}$`)
	alsaHwPattern = regexp.MustCompile(`\(hw:(\d+),\d+\)`)
)

// matchesInputDevice compares a PortAudio device name with a lower-case filter:
// a USB ID (vendor:product) or a part of the name. The ID tells apart cards
// with equal names, whose ALSA numbers change from boot to boot
func matchesInputDevice(name, filter, asoundDir string) bool {
	if !usbIDPattern.MatchString(filter) {
		return strings.Contains(strings.ToLower(name), filter)
	}
	hw := alsaHwPattern.FindStringSubmatch(name)
	if hw == nil {
		return false
	}
	id, err := os.ReadFile(filepath.Join(asoundDir, "card"+hw[1], "usbid"))
	return err == nil && strings.TrimSpace(string(id)) == filter
}

// findInputDevice returns the device matching nameFilter (see
// matchesInputDevice), or the system default when the filter is empty
func findInputDevice(nameFilter string) (*portaudio.DeviceInfo, error) {
	if nameFilter == "" {
		return portaudio.DefaultInputDevice()
	}

	devices, err := portaudio.Devices()
	if err != nil {
		return nil, err
	}

	lower := strings.ToLower(nameFilter)
	for _, d := range devices {
		if d.MaxInputChannels > 0 && matchesInputDevice(d.Name, lower, "/proc/asound") {
			return d, nil
		}
	}
	return nil, fmt.Errorf("no input device matching %q", nameFilter)
}

// playBeep plays a short xylophone-like notification sound
func playBeep() {
	numSamples := int(float64(SampleRate) * BeepDuration)
	samples := make([]float32, BeepBufferSize)

	stream, err := portaudio.OpenDefaultStream(0, 1, float64(SampleRate), BeepBufferSize, samples)
	if err != nil {
		log.Printf("beep: failed to open stream: %v", err)
		return
	}
	defer stream.Close()

	if err = stream.Start(); err != nil {
		log.Printf("beep: failed to start stream: %v", err)
		return
	}
	defer stream.Stop()
	totalSamples := 0
	for totalSamples < numSamples {
		samplesInBuffer := BeepBufferSize
		if totalSamples+samplesInBuffer > numSamples {
			samplesInBuffer = numSamples - totalSamples
		}

		for i := 0; i < samplesInBuffer; i++ {
			t := float64(totalSamples+i) / float64(SampleRate)
			envelope := math.Exp(-4.5 * t / BeepDuration)
			fundamental := math.Sin(2 * math.Pi * BeepFrequency * t)
			harmonic2 := 0.3 * math.Sin(2*math.Pi*BeepFrequency*2*t)
			harmonic3 := 0.15 * math.Sin(2*math.Pi*BeepFrequency*3*t)
			harmonic4 := 0.08 * math.Sin(2*math.Pi*BeepFrequency*4*t)
			sample := fundamental + harmonic2 + harmonic3 + harmonic4
			samples[i] = float32(0.25 * sample * envelope)
		}

		if err = stream.Write(); err != nil {
			log.Printf("beep: write error: %v", err)
			return
		}

		totalSamples += samplesInBuffer
	}

	time.Sleep(time.Duration(BeepDuration*1000) * time.Millisecond)
}

func (ar *AudioRecorder) StartRecording(filename string) error {
	ar.mutex.Lock()
	defer ar.mutex.Unlock()

	if ar.recording {
		return fmt.Errorf("already recording")
	}

	file, err := os.Create(filename)
	if err != nil {
		return err
	}
	ar.outputFile = file
	ar.dataSize = 0
	ar.peak = 0
	writeWavHeader(file, 0, ar.sampleRate)
	ar.writer = bufio.NewWriterSize(file, 64*1024)

	stream, err := ar.openStream()
	if err != nil {
		// The device may be in the middle of a reset: recordingLoop retries
		log.Printf("open error: %v", err)
	} else {
		ar.stream = stream
	}

	ar.recording = true
	ar.stopChan = make(chan struct{})
	ar.doneChan = make(chan struct{})

	go ar.recordingLoop()

	return nil
}

func (ar *AudioRecorder) StopRecording() error {
	ar.mutex.Lock()
	defer ar.mutex.Unlock()

	if !ar.recording {
		return nil
	}

	close(ar.stopChan)

	<-ar.doneChan

	ar.closeStream()

	if ar.outputFile != nil {
		if err := ar.writer.Flush(); err != nil {
			log.Printf("flush error: %v", err)
		}
		writeWavHeader(ar.outputFile, ar.dataSize, ar.sampleRate)
		ar.outputFile.Close()
		ar.outputFile = nil
		ar.writer = nil
	}

	log.Printf("captured %.2fs, peak level %.3f", ar.Duration(), ar.peak)

	ar.recording = false
	return nil
}

// Duration returns the length of the last take in seconds
func (ar *AudioRecorder) Duration() float64 {
	return float64(ar.dataSize) / float64(ar.sampleRate*NumChannels*BitsPerSample/8)
}

// waitForSamples polls until a whole block can be read without blocking.
// Pa_ReadStream never returns once the device is gone, so it must not be
// called before the samples are there. Returns false when asked to stop
func (ar *AudioRecorder) waitForSamples() (bool, error) {
	deadline := time.Now().Add(InputStallTimeout)
	for {
		select {
		case <-ar.stopChan:
			return false, nil
		default:
		}

		available, err := ar.stream.AvailableToRead()
		if err != nil && err != portaudio.InputOverflowed {
			return false, err
		}
		if err == nil && available >= len(ar.inputBuffer) {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, fmt.Errorf("no samples for %v", InputStallTimeout)
		}
		time.Sleep(InputPollInterval)
	}
}

// reopenStream retries until the device is back. Returns false when asked to
// stop or when the attempts have run out
func (ar *AudioRecorder) reopenStream(attempts *int) bool {
	for *attempts < InputMaxReopens {
		*attempts++
		select {
		case <-ar.stopChan:
			return false
		case <-time.After(InputReopenDelay):
		}

		stream, err := ar.openStream()
		if err == nil {
			ar.stream = stream
			log.Printf("input stream reopened, attempt %d", *attempts)
			return true
		}
		log.Printf("reopen error: %v", err)
	}
	log.Print("input device did not come back, giving up")
	return false
}

func (ar *AudioRecorder) recordingLoop() {
	defer close(ar.doneChan)

	pcm := make([]byte, len(ar.inputBuffer)*BitsPerSample/8)
	reopens := 0

	if ar.stream == nil && !ar.reopenStream(&reopens) {
		return
	}

	for {
		select {
		case <-ar.stopChan:
			return
		default:
			ready, err := ar.waitForSamples()
			if err == nil && !ready {
				return
			}
			if err == nil {
				err = ar.stream.Read()
			}
			if err == portaudio.InputOverflowed {
				// An overflow only means PortAudio dropped some frames while we
				// were busy; the stream stays usable, so keep the take going
				// instead of silently ending up with an empty WAV
				log.Printf("stream read error: %v", err)
				continue
			}
			if err != nil {
				log.Printf("input stream lost: %v, reopening", err)
				ar.closeStream()
				if !ar.reopenStream(&reopens) {
					return
				}
				continue
			}
			reopens = 0

			for i, sample := range ar.inputBuffer {
				if sample > 1 {
					sample = 1
				} else if sample < -1 {
					sample = -1
				}
				if abs := float32(math.Abs(float64(sample))); abs > ar.peak {
					ar.peak = abs
				}
				binary.LittleEndian.PutUint16(pcm[i*2:], uint16(int16(sample*32767)))
			}

			if _, err := ar.writer.Write(pcm); err != nil {
				log.Printf("write error: %v", err)
				return
			}
			ar.dataSize += len(pcm)
		}
	}
}

// transcribeAudio sends audio file to the configured speech recognition provider
func transcribeAudio(filename string) (string, error) {
	switch TRANSCRIBE_PROVIDER {
	case ProviderTinyASR:
		return tinyASR.Transcribe(filename)
	case ProviderDeepgram:
		return transcribeDeepgram(filename)
	}
	return transcribeOpenAI(filename)
}

// TinyASR runs Telegram's offline speech recognition in a helper process that
// keeps the model loaded between takes (see tinyasr/src/main.rs)
type TinyASR struct {
	command []string
	timeout time.Duration
	mutex   sync.Mutex
	process *exec.Cmd // nil when the helper is not running
	stdin   io.WriteCloser
	stdout  *bufio.Reader
}

// NewTinyASR checks that scripts/install-tinyasr.sh has been run
func NewTinyASR(dir, model, language string) (*TinyASR, error) {
	command := []string{
		filepath.Join(dir, "tinyasr-helper"),
		filepath.Join(dir, model+".tzf"),
		filepath.Join(dir, "silero_vad.onnx"),
	}
	for _, file := range command {
		if _, err := os.Stat(file); err != nil {
			return nil, fmt.Errorf("%v (run scripts/install-tinyasr.sh)", err)
		}
	}
	threads := min(runtime.NumCPU(), TinyASRMaxThreads)
	command = append(command, language, strconv.Itoa(threads))
	return &TinyASR{command: command, timeout: APITimeout}, nil
}

// Start loads the model unless the helper is already running
func (t *TinyASR) Start() error {
	t.mutex.Lock()
	defer t.mutex.Unlock()
	return t.start()
}

func (t *TinyASR) start() error {
	if t.process != nil {
		return nil
	}

	// The helper exits by itself when its stdin closes, i.e. together with us
	cmd := exec.Command(t.command[0], t.command[1:]...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start TinyASR: %v", err)
	}
	t.process, t.stdin, t.stdout = cmd, stdin, bufio.NewReader(stdout)

	reply, err := t.readLine()
	if err != nil {
		return err
	}
	if reply != "READY" {
		t.stop()
		return fmt.Errorf("TinyASR failed to load: %s", strings.TrimPrefix(reply, "ERR "))
	}
	return nil
}

// stop kills the helper; the next take starts a new one
func (t *TinyASR) stop() {
	t.process.Process.Kill()
	t.process.Wait()
	t.process = nil
}

// readLine returns the next reply; a helper that died or hung is stopped
func (t *TinyASR) readLine() (string, error) {
	process := t.process.Process
	timer := time.AfterFunc(t.timeout, func() { process.Kill() })
	line, err := t.stdout.ReadString('\n')
	if inTime := timer.Stop(); err != nil {
		t.stop()
		if !inTime {
			return "", fmt.Errorf("TinyASR did not answer in %v", t.timeout)
		}
		return "", fmt.Errorf("TinyASR exited unexpectedly: %v", err)
	}
	return strings.TrimSuffix(line, "\n"), nil
}

// Transcribe returns the text of a WAV file
func (t *TinyASR) Transcribe(filename string) (string, error) {
	t.mutex.Lock()
	defer t.mutex.Unlock()

	if err := t.start(); err != nil {
		return "", err
	}
	if _, err := fmt.Fprintln(t.stdin, filename); err != nil {
		// It died since the last take: give it one fresh start
		t.stop()
		if err := t.start(); err != nil {
			return "", err
		}
		if _, err := fmt.Fprintln(t.stdin, filename); err != nil {
			t.stop()
			return "", fmt.Errorf("failed to send audio to TinyASR: %v", err)
		}
	}

	reply, err := t.readLine()
	if err != nil {
		return "", err
	}
	text, ok := strings.CutPrefix(reply, "OK ")
	if !ok {
		return "", fmt.Errorf("TinyASR error: %s", strings.TrimPrefix(reply, "ERR "))
	}
	return strings.TrimSpace(text), nil
}

// transcribeDeepgram sends the raw WAV file to Deepgram's pre-recorded API
func transcribeDeepgram(filename string) (string, error) {
	audio, err := os.ReadFile(filename)
	if err != nil {
		return "", fmt.Errorf("failed to read audio file: %v", err)
	}

	params := url.Values{}
	params.Set("model", DEEPGRAM_MODEL)
	params.Set("language", DEEPGRAM_LANGUAGE)
	params.Set("smart_format", "true")

	req, err := http.NewRequest("POST", "https://api.deepgram.com/v1/listen?"+params.Encode(), bytes.NewReader(audio))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %v", err)
	}
	req.Header.Set("Authorization", "Token "+DEEPGRAM_API_KEY)
	req.Header.Set("Content-Type", "audio/wav")

	client := &http.Client{Timeout: APITimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Deepgram API error (status %d): %s", resp.StatusCode, string(body))
	}

	var result DeepgramResponse
	if err = json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("failed to parse response: %v", err)
	}
	if len(result.Results.Channels) == 0 || len(result.Results.Channels[0].Alternatives) == 0 {
		return "", fmt.Errorf("Deepgram returned no transcript")
	}

	return strings.TrimSpace(result.Results.Channels[0].Alternatives[0].Transcript), nil
}

// transcribeOpenAI sends audio file to OpenAI transcription API
func transcribeOpenAI(filename string) (string, error) {
	file, err := os.Open(filename)
	if err != nil {
		return "", fmt.Errorf("failed to open audio file: %v", err)
	}
	defer file.Close()

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	fileWriter, err := writer.CreateFormFile("file", filename)
	if err != nil {
		return "", fmt.Errorf("failed to create form file: %v", err)
	}

	if _, err = io.Copy(fileWriter, file); err != nil {
		return "", fmt.Errorf("failed to copy file data: %v", err)
	}

	writer.WriteField("model", WHISPER_MODEL)
	if WHISPER_LANGUAGE != "" {
		writer.WriteField("language", WHISPER_LANGUAGE)
	}
	if WHISPER_PROMPT != "" {
		writer.WriteField("prompt", WHISPER_PROMPT)
	}
	writer.WriteField("temperature", "0")
	writer.Close()

	req, err := http.NewRequest("POST", "https://api.openai.com/v1/audio/transcriptions", &buf)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %v", err)
	}

	req.Header.Set("Authorization", "Bearer "+OPENAI_API_KEY)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	client := &http.Client{Timeout: APITimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %v", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %v", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("API error (status %d): %s", resp.StatusCode, string(body))
	}

	var whisperResp WhisperResponse
	if err = json.Unmarshal(body, &whisperResp); err != nil {
		return "", fmt.Errorf("failed to parse response: %v", err)
	}

	return strings.TrimSpace(whisperResp.Text), nil
}

// getActiveWindowClass returns WM_CLASS of the currently focused window
func getActiveWindowClass() string {
	out, err := exec.Command("xprop", "-root", "_NET_ACTIVE_WINDOW").Output()
	if err != nil {
		log.Printf("xprop root failed: %v", err)
		return ""
	}
	log.Printf("xprop root: %s", strings.TrimSpace(string(out)))

	// Parse: _NET_ACTIVE_WINDOW(WINDOW): window id # 0xa800003, 0x0
	raw := string(out)
	idx := strings.Index(raw, "# ")
	if idx == -1 {
		log.Print("xprop: no window id found")
		return ""
	}
	rest := strings.TrimSpace(raw[idx+2:])
	windowID := strings.TrimRight(strings.Fields(rest)[0], ",")
	log.Printf("active window ID: %s", windowID)

	out, err = exec.Command("xprop", "-id", windowID, "WM_CLASS").Output()
	if err != nil {
		log.Printf("xprop WM_CLASS failed: %v", err)
		return ""
	}

	wmClass := strings.TrimSpace(string(out))
	log.Printf("WM_CLASS: %s", wmClass)
	return wmClass
}

// isTerminalWindow checks if WM_CLASS belongs to a terminal emulator
func isTerminalWindow(wmClass string) bool {
	lower := strings.ToLower(wmClass)
	terminals := []string{
		"terminal", "konsole", "alacritty", "kitty", "tilix",
		"terminator", "guake", "yakuake", "urxvt", "rxvt",
		"xterm", "wezterm", "sakura", "terminology", "st-256color",
	}
	for _, t := range terminals {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}

// copyToClipboardAndPaste copies text to clipboard, pastes it, and restores previous clipboard content
func copyToClipboardAndPaste(text string) error {
	if text == "" {
		return nil
	}

	previousClipboard, _ := robotgo.ReadAll()

	robotgo.WriteAll(text)
	time.Sleep(100 * time.Millisecond)

	wmClass := getActiveWindowClass()
	if isTerminalWindow(wmClass) {
		log.Print("terminal detected, using ctrl+shift+v")
		robotgo.KeyTap("v", "ctrl", "shift")
	} else {
		log.Print("non-terminal window, using ctrl+v")
		robotgo.KeyTap("v", "ctrl")
	}

	time.Sleep(200 * time.Millisecond)

	robotgo.WriteAll(previousClipboard)

	return nil
}

// startMicIcon shows a microphone next to the mouse pointer while recording
func startMicIcon() (stop func()) {
	return startIndicator([][]byte{renderIcon(micDistance)})
}

// startSpinner shows a loading ring next to the mouse pointer while speech is
// being recognized
func startSpinner() (stop func()) {
	return startIndicator(renderSpinnerFrames())
}

// startIndicator loops the frames next to the mouse pointer and returns a
// function that removes them. The pointer itself is left untouched. The
// indicator is purely cosmetic, so any X11 failure is only logged.
func startIndicator(frames [][]byte) (stop func()) {
	stopChan := make(chan struct{})
	doneChan := make(chan struct{})

	go func() {
		defer close(doneChan)
		if err := runIndicator(frames, stopChan); err != nil {
			log.Printf("indicator error: %v", err)
		}
	}()

	return func() {
		close(stopChan)
		<-doneChan
	}
}

// runIndicator draws the frames in a click-through window that follows the
// pointer until stopChan is closed
func runIndicator(frames [][]byte, stopChan <-chan struct{}) error {
	conn, err := xgb.NewConn()
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := shape.Init(conn); err != nil {
		return err
	}

	screen := xproto.Setup(conn).DefaultScreen(conn)
	visual, ok := findARGBVisual(screen)
	if !ok {
		return fmt.Errorf("no 32-bit visual")
	}

	colormap, err := xproto.NewColormapId(conn)
	if err != nil {
		return err
	}
	if err := xproto.CreateColormapChecked(conn, xproto.ColormapAllocNone, colormap, screen.Root, visual).Check(); err != nil {
		return err
	}

	win, err := xproto.NewWindowId(conn)
	if err != nil {
		return err
	}
	// Override-redirect keeps the window manager from decorating or focusing it
	if err := xproto.CreateWindowChecked(conn, 32, win, screen.Root, 0, 0, IndicatorSize, IndicatorSize, 0,
		xproto.WindowClassInputOutput, visual,
		xproto.CwBackPixel|xproto.CwBorderPixel|xproto.CwOverrideRedirect|xproto.CwColormap,
		[]uint32{0, 0, 1, uint32(colormap)}).Check(); err != nil {
		return err
	}

	// An empty input region lets clicks through to the window below
	if err := shape.RectanglesChecked(conn, shape.SoSet, shape.SkInput, xproto.ClipOrderingUnsorted, win, 0, 0, nil).Check(); err != nil {
		return err
	}

	composited := hasCompositor(conn)

	gc, err := xproto.NewGcontextId(conn)
	if err != nil {
		return err
	}
	if err := xproto.CreateGCChecked(conn, gc, xproto.Drawable(win), 0, nil).Check(); err != nil {
		return err
	}

	ticker := time.NewTicker(IndicatorTick)
	defer ticker.Stop()

	for i := 0; ; i++ {
		pointer, err := xproto.QueryPointer(conn, screen.Root).Reply()
		if err != nil {
			return err
		}
		x, y := indicatorPosition(int(pointer.RootX), int(pointer.RootY), int(screen.WidthInPixels))
		xproto.ConfigureWindow(conn, win,
			xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowStackMode,
			[]uint32{uint32(x), uint32(y), xproto.StackModeAbove})
		frame := frames[i%len(frames)]
		// Without a compositor alpha is ignored, so cut the icon out of the window
		if !composited {
			shape.Rectangles(conn, shape.SoSet, shape.SkBounding, xproto.ClipOrderingUnsorted, win, 0, 0, opaquePixels(frame))
		}
		if i == 0 {
			xproto.MapWindow(conn, win)
		}
		xproto.PutImage(conn, xproto.ImageFormatZPixmap, xproto.Drawable(win), gc,
			IndicatorSize, IndicatorSize, 0, 0, 0, 32, frame)

		select {
		case <-stopChan:
			return xproto.DestroyWindowChecked(conn, win).Check()
		case <-ticker.C:
		}
	}
}

// indicatorPosition places the icon above and to the right of the pointer,
// switching to the left or below when there is no room at the screen edge
func indicatorPosition(pointerX, pointerY, screenWidth int) (x, y int) {
	x = pointerX + IndicatorOffsetX
	if x+IndicatorSize > screenWidth {
		x = pointerX - IndicatorOffsetX - IndicatorSize
	}
	y = pointerY - IndicatorOffsetY - IndicatorSize
	if y < 0 {
		y = pointerY + IndicatorBelow
	}
	return x, y
}

func findARGBVisual(screen *xproto.ScreenInfo) (xproto.Visualid, bool) {
	for _, depth := range screen.AllowedDepths {
		if depth.Depth != 32 {
			continue
		}
		for _, v := range depth.Visuals {
			if v.Class == xproto.VisualClassTrueColor {
				return v.VisualId, true
			}
		}
	}
	return 0, false
}

// hasCompositor reports whether a compositing manager owns the default screen
func hasCompositor(conn *xgb.Conn) bool {
	name := fmt.Sprintf("_NET_WM_CM_S%d", conn.DefaultScreen)
	atom, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return false
	}
	owner, err := xproto.GetSelectionOwner(conn, atom.Atom).Reply()
	return err == nil && owner.Owner != xproto.WindowNone
}

// renderSpinnerFrames draws one revolution of the ring
func renderSpinnerFrames() [][]byte {
	const center = IndicatorSize / 2.0

	frames := make([][]byte, SpinnerFrames)
	for f := range frames {
		sin, cos := math.Sincos(2 * math.Pi * float64(f) / SpinnerFrames)
		frames[f] = renderIcon(func(x, y float64) float64 {
			dx, dy := x-center, y-center
			// Rotate the pixel back instead of rotating the arc
			return arcDistance(dx*cos+dy*sin, dy*cos-dx*sin, SpinnerRadius, math.Pi*SpinnerArc) - SpinnerThickness/2
		})
	}
	return frames
}

// micDistance is the signed distance to a microphone: a capsule in a U-shaped
// holder on a stand
func micDistance(x, y float64) float64 {
	const (
		center = IndicatorSize / 2.0
		stroke = 0.9 // half of the holder line width
	)
	capsule := segmentDistance(x, y, center, 6.5, center, 10.5) - 3.2
	holder := arcDistance(y-10.5, x-center, 5.8, math.Pi/2) - stroke
	stem := segmentDistance(x, y, center, 16.3, center, 19.8) - stroke
	base := segmentDistance(x, y, 8.5, 19.8, 15.5, 19.8) - stroke
	return min(capsule, holder, stem, base)
}

// arcDistance returns the distance to an arc around the origin that spans
// halfAngle to both sides of the positive x axis
func arcDistance(x, y, radius, halfAngle float64) float64 {
	if math.Abs(math.Atan2(y, x)) <= halfAngle {
		return math.Abs(math.Hypot(x, y) - radius)
	}
	sin, cos := math.Sincos(halfAngle)
	return math.Hypot(x-radius*cos, math.Abs(y)-radius*sin)
}

// segmentDistance returns the distance from (x, y) to a line segment
func segmentDistance(x, y, x1, y1, x2, y2 float64) float64 {
	dx, dy := x2-x1, y2-y1
	t := ((x-x1)*dx + (y-y1)*dy) / (dx*dx + dy*dy)
	t = max(0, min(1, t))
	return math.Hypot(x-x1-t*dx, y-y1-t*dy)
}

// renderIcon draws a white shape with a black outline, readable on any
// background, as premultiplied BGRA. distance is negative inside the shape.
func renderIcon(distance func(x, y float64) float64) []byte {
	img := make([]byte, IndicatorSize*IndicatorSize*4)
	for y := 0; y < IndicatorSize; y++ {
		for x := 0; x < IndicatorSize; x++ {
			d := distance(float64(x)+0.5, float64(y)+0.5)
			white := byte(255 * max(0, min(1, 0.5-d)))
			alpha := byte(255 * max(0, min(1, 0.5+IndicatorOutline-d)))
			copy(img[(y*IndicatorSize+x)*4:], []byte{white, white, white, alpha})
		}
	}
	return img
}

// opaquePixels returns the mostly visible pixels of a frame as 1x1 rectangles
func opaquePixels(img []byte) []xproto.Rectangle {
	var rects []xproto.Rectangle
	for i := 0; i < len(img)/4; i++ {
		if img[i*4+3] >= 128 {
			rects = append(rects, xproto.Rectangle{
				X: int16(i % IndicatorSize), Y: int16(i / IndicatorSize), Width: 1, Height: 1,
			})
		}
	}
	return rects
}

func main() {
	execPath, err := os.Executable()
	if err != nil {
		log.Fatal("failed to get executable path: ", err)
	}
	execDir := filepath.Dir(execPath)

	if err := godotenv.Load(filepath.Join(execDir, ".env")); err != nil {
		log.Fatalf("failed to load .env: %v", err)
	}

	OPENAI_API_KEY = os.Getenv("OPENAI_API_KEY")
	DEEPGRAM_API_KEY = os.Getenv("DEEPGRAM_API_KEY")

	// Without an explicit choice, a Deepgram key is enough to switch to Deepgram
	TRANSCRIBE_PROVIDER = strings.ToLower(os.Getenv("TRANSCRIBE_PROVIDER"))
	if TRANSCRIBE_PROVIDER == "" {
		TRANSCRIBE_PROVIDER = ProviderOpenAI
		if DEEPGRAM_API_KEY != "" {
			TRANSCRIBE_PROVIDER = ProviderDeepgram
		}
	}
	switch TRANSCRIBE_PROVIDER {
	case ProviderOpenAI:
		if OPENAI_API_KEY == "" {
			log.Fatal("OPENAI_API_KEY not set")
		}
	case ProviderDeepgram:
		if DEEPGRAM_API_KEY == "" {
			log.Fatal("DEEPGRAM_API_KEY not set")
		}
	case ProviderTinyASR:
		model := os.Getenv("TINYASR_MODEL")
		if model == "" {
			model = "en-ru-uk"
		}
		language := os.Getenv("TINYASR_LANGUAGE")
		if language == "" {
			language = "ru"
		}
		if tinyASR, err = NewTinyASR(filepath.Join(execDir, ".tinyasr"), model, language); err != nil {
			log.Fatalf("TinyASR is not installed: %v", err)
		}
		// Load the model in advance so that the first take is fast too
		go func() {
			if err := tinyASR.Start(); err != nil {
				log.Print(err)
				return
			}
			log.Printf("TinyASR ready: model %s, language %s", model, language)
		}()
	default:
		log.Fatalf("unknown TRANSCRIBE_PROVIDER %q", TRANSCRIBE_PROVIDER)
	}
	log.Printf("speech recognition provider: %s", TRANSCRIBE_PROVIDER)

	DEEPGRAM_MODEL = os.Getenv("DEEPGRAM_MODEL")
	if DEEPGRAM_MODEL == "" {
		DEEPGRAM_MODEL = "nova-3"
	}

	DEEPGRAM_LANGUAGE = os.Getenv("DEEPGRAM_LANGUAGE")
	if DEEPGRAM_LANGUAGE == "" {
		DEEPGRAM_LANGUAGE = "multi"
	}

	WHISPER_MODEL = os.Getenv("WHISPER_MODEL")
	if WHISPER_MODEL == "" {
		WHISPER_MODEL = "gpt-4o-transcribe"
	}

	WHISPER_LANGUAGE = os.Getenv("WHISPER_LANGUAGE")

	WHISPER_PROMPT = os.Getenv("WHISPER_PROMPT")
	if WHISPER_PROMPT == "" {
		WHISPER_PROMPT = DefaultPrompt
	}

	portaudio.Initialize()
	defer portaudio.Terminate()

	voicesDir := filepath.Join(execDir, ".voices")
	if err := os.MkdirAll(voicesDir, 0755); err != nil {
		log.Fatalf("failed to create .voices dir: %v", err)
	}

	device, err := findInputDevice(os.Getenv("AUDIO_INPUT_DEVICE"))
	if err != nil {
		log.Fatalf("failed to find input device: %v", err)
	}
	log.Printf("input device: %s (%s, %.0f Hz)", device.Name, device.HostApi.Name, device.DefaultSampleRate)

	recorder := NewAudioRecorder(device)
	var currentFilename string
	var stopMicIcon func()

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)

	evChan := hook.Start()
	defer hook.End()

	phrasesFile := filepath.Join(execDir, "phrases.txt")

	fmt.Println("Hold F9 to record, release to stop and transcribe.")

loop:
	for {
		select {
		case ev := <-evChan:
			if ev.Kind == hook.KeyDown && ev.Rawcode == F9KeyCode && !recorder.recording {
				playBeep()
				currentFilename = filepath.Join(voicesDir, fmt.Sprintf("voice_%s.wav", time.Now().Format("2006-01-02_15-04-05")))
				log.Printf("recording: %s", currentFilename)
				if err := recorder.StartRecording(currentFilename); err != nil {
					log.Printf("start error: %v", err)
				} else {
					stopMicIcon = startMicIcon()
				}
			}
			if ev.Kind == hook.KeyUp && ev.Rawcode == F9KeyCode && recorder.recording {
				log.Print("stopped")
				stopMicIcon()
				if err := recorder.StopRecording(); err != nil {
					log.Printf("stop error: %v", err)
					continue
				}
				stopSpinner := startSpinner()
				playBeep()

				if recorder.Duration() < MinRecordSeconds {
					log.Printf("recording too short (%.2fs), skipping", recorder.Duration())
					stopSpinner()
					continue
				}

				text, err := transcribeAudio(currentFilename)
				stopSpinner()
				if err != nil {
					log.Printf("transcribe error: %v", err)
					continue
				}
				log.Printf("text: %s", text)
				if text == "" {
					continue
				}

				// Remove trailing ellipsis
				textToInsert := text
				if strings.HasSuffix(text, "...") {
					textToInsert = strings.TrimSuffix(text, "...") + " "
				}

				// Replace pointer phrases with clipboard content
				phrases, err := loadPhrases(phrasesFile)
				if err != nil {
					log.Printf("load phrases error: %v", err)
				} else {
					textToInsert = replacePointerPhrases(textToInsert, phrases)
				}

				copyToClipboardAndPaste(textToInsert)
			}
		case <-sigs:
			break loop
		}
	}
}

// loadPhrases reads pointer phrases from a text file (one phrase per line)
func loadPhrases(filename string) ([]string, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}
	var phrases []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			phrases = append(phrases, line)
		}
	}
	return phrases, nil
}

// replacePointerPhrases replaces Russian pointer phrases with clipboard content
func replacePointerPhrases(text string, phrases []string) string {
	lowerText := strings.ToLower(text)
	hasPhrase := false
	for _, p := range phrases {
		if strings.Contains(lowerText, p) {
			hasPhrase = true
			break
		}
	}
	if !hasPhrase {
		return text
	}

	clipboardContent, err := robotgo.ReadAll()
	if err != nil {
		return text
	}

	for _, phrase := range phrases {
		text = strings.ReplaceAll(text, phrase, clipboardContent)
		capitalized := strings.ToUpper(string([]rune(phrase)[0])) + string([]rune(phrase)[1:])
		text = strings.ReplaceAll(text, capitalized, clipboardContent)
		text = strings.ReplaceAll(text, strings.ToUpper(phrase), clipboardContent)
	}
	return text
}
