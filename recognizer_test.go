package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeStream delivers samples at once, or never when it is dead
type fakeStream struct{ dead bool }

func (s *fakeStream) AvailableToRead() (int, error) {
	if s.dead {
		return 0, nil
	}
	return InputBufferSize, nil
}

func (s *fakeStream) Read() error {
	if s.dead {
		select {} // what Pa_ReadStream does after a USB reset
	}
	time.Sleep(time.Millisecond)
	return nil
}

func (s *fakeStream) Abort() error { return nil }
func (s *fakeStream) Close() error { return nil }

// record makes a take with the first deadStreams streams delivering nothing
func record(t *testing.T, deadStreams int, length time.Duration) (ar *AudioRecorder, opened int) {
	t.Helper()
	ar = &AudioRecorder{sampleRate: SampleRate, inputBuffer: make([]float32, InputBufferSize)}
	ar.openStream = func() (inputStream, error) {
		opened++
		if opened == 2 {
			return nil, errors.New("device is resetting")
		}
		return &fakeStream{dead: opened <= deadStreams}, nil
	}
	if err := ar.StartRecording(filepath.Join(t.TempDir(), "a.wav")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(length)

	stopped := make(chan error, 1)
	go func() { stopped <- ar.StopRecording() }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("StopRecording hung")
	}
	return ar, opened
}

func TestRecorderReopensDeadStream(t *testing.T) {
	ar, opened := record(t, 1, InputStallTimeout+2*InputReopenDelay+300*time.Millisecond)
	if opened != 3 || ar.dataSize == 0 {
		t.Fatalf("opened %d streams, captured %d bytes", opened, ar.dataSize)
	}
}

func TestRecorderStopsOnDeadStream(t *testing.T) {
	ar, _ := record(t, 100, 50*time.Millisecond)
	if ar.recording || ar.dataSize != 0 {
		t.Fatalf("recording %v, captured %d bytes", ar.recording, ar.dataSize)
	}
}

// fakeTinyASR runs a shell script in place of the real helper
func fakeTinyASR(t *testing.T, script string) *TinyASR {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helper.sh")
	if err := os.WriteFile(path, []byte(script), 0644); err != nil {
		t.Fatal(err)
	}
	asr := &TinyASR{command: []string{"/bin/sh", path}, timeout: 2 * time.Second}
	t.Cleanup(func() {
		if asr.process != nil {
			asr.stop()
		}
	})
	return asr
}

func TestTinyASRReplies(t *testing.T) {
	asr := fakeTinyASR(t, `echo READY
while read -r f; do case $f in bad) echo "ERR broken file";; none) echo "OK ";; *) echo "OK text of $f";; esac; done`)

	if text, err := asr.Transcribe("a b.wav"); err != nil || text != "text of a b.wav" {
		t.Fatalf("got %q, %v", text, err)
	}
	if _, err := asr.Transcribe("bad"); err == nil || !strings.Contains(err.Error(), "broken file") {
		t.Fatalf("got error %v", err)
	}
	if text, err := asr.Transcribe("none"); err != nil || text != "" {
		t.Fatalf("got %q, %v", text, err)
	}
}

func TestTinyASRRestartsAfterDeath(t *testing.T) {
	asr := fakeTinyASR(t, `echo READY; while read -r f; do echo "OK $f"; done`)
	if err := asr.Start(); err != nil {
		t.Fatal(err)
	}
	asr.process.Process.Kill()
	asr.process.Process.Wait()

	if text, err := asr.Transcribe("a.wav"); err != nil || text != "a.wav" {
		t.Fatalf("got %q, %v", text, err)
	}
}

func TestTinyASRFailures(t *testing.T) {
	asr := fakeTinyASR(t, `echo "ERR no such language"; exit 1`)
	if err := asr.Start(); err == nil || !strings.Contains(err.Error(), "no such language") {
		t.Fatalf("got error %v", err)
	}

	asr = fakeTinyASR(t, `echo READY; read -r f; exec sleep 60`)
	asr.timeout = 200 * time.Millisecond
	if _, err := asr.Transcribe("a.wav"); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("got error %v", err)
	}
	if asr.process != nil {
		t.Fatal("hung helper is still registered as running")
	}
}

// Runs the real model on TINYASR_TEST_WAV when it is set
func TestTinyASRReal(t *testing.T) {
	wav := os.Getenv("TINYASR_TEST_WAV")
	if wav == "" {
		t.Skip("TINYASR_TEST_WAV not set")
	}
	asr, err := NewTinyASR(".tinyasr", "en-ru-uk", "ru")
	if err != nil {
		t.Fatal(err)
	}
	if err := asr.Start(); err != nil {
		t.Fatal(err)
	}
	defer asr.stop()
	start := time.Now()
	text, err := asr.Transcribe(wav)
	if err != nil || text == "" {
		t.Fatalf("got %q, %v", text, err)
	}
	t.Logf("%v: %s", time.Since(start), text)
}

func TestRecorderRetriesFailedOpen(t *testing.T) {
	opened := 0
	ar := &AudioRecorder{sampleRate: SampleRate, inputBuffer: make([]float32, InputBufferSize)}
	ar.openStream = func() (inputStream, error) {
		opened++
		if opened < 3 {
			return nil, errors.New("device is resetting")
		}
		return &fakeStream{}, nil
	}
	if err := ar.StartRecording(filepath.Join(t.TempDir(), "a.wav")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2*InputReopenDelay + 300*time.Millisecond)
	if err := ar.StopRecording(); err != nil || opened != 3 || ar.dataSize == 0 {
		t.Fatalf("%v, opened %d times, captured %d bytes", err, opened, ar.dataSize)
	}
}

func TestMatchesInputDevice(t *testing.T) {
	dir := t.TempDir()
	for card, id := range map[string]string{"card2": "0d8c:013a\n", "card3": "08bb:2902\n"} {
		if err := os.Mkdir(filepath.Join(dir, card), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, card, "usbid"), []byte(id), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, filter string
		want         bool
	}{
		{"USB PnP Sound Device: Audio (hw:2,0)", "08bb:2902", false},
		{"USB PnP Sound Device: Audio (hw:3,0)", "08bb:2902", true},
		{"HDA Intel PCH: ALC1220 Analog (hw:0,0)", "08bb:2902", false},
		{"default", "08bb:2902", false},
		{"USB PnP Sound Device: Audio (hw:2,0)", "usb pnp", true},
		{"default", "usb pnp", false},
	} {
		if got := matchesInputDevice(c.name, c.filter, dir); got != c.want {
			t.Errorf("%q with %q: got %v", c.name, c.filter, got)
		}
	}
}
