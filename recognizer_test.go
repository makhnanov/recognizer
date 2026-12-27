package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
