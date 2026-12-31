package models

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func createTTSModel(t *testing.T, dir, voiceID string) {
	t.Helper()
	for _, name := range []string{voiceID + ".onnx", voiceID + ".onnx.json", "tokens.txt"} {
		writeModelFile(t, dir, name)
	}
	dataDir := filepath.Join(dir, "espeak-ng-data")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeModelFile(t, dataDir, "phontab")
}

func TestValidateTTS(t *testing.T) {
	dir := t.TempDir()
	voiceID := "en_US-ljspeech-medium"
	createTTSModel(t, dir, voiceID)
	paths, err := ValidateTTS(dir, voiceID)
	if err != nil {
		t.Fatal(err)
	}
	if paths.Dir != dir || paths.VoiceID != voiceID ||
		paths.Model != filepath.Join(dir, voiceID+".onnx") ||
		paths.Config != filepath.Join(dir, voiceID+".onnx.json") ||
		paths.Tokens != filepath.Join(dir, "tokens.txt") ||
		paths.DataDir != filepath.Join(dir, "espeak-ng-data") {
		t.Fatalf("paths = %+v", paths)
	}
}

func TestValidateTTSRejectsUnsafeVoiceID(t *testing.T) {
	dir := t.TempDir()
	for _, voiceID := range []string{"", ".", "..", "../voice", `..\voice`, "a/b", "a\\b", "a\x00b"} {
		if _, err := ValidateTTS(dir, voiceID); err == nil {
			t.Fatalf("voice id %q was accepted", voiceID)
		}
	}
}

func TestValidateTTSMissingFiles(t *testing.T) {
	voiceID := "en_US-ljspeech-medium"
	for name, remove := range map[string]string{
		"model":   voiceID + ".onnx",
		"config":  voiceID + ".onnx.json",
		"tokens":  "tokens.txt",
		"phontab": "espeak-ng-data/phontab",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			createTTSModel(t, dir, voiceID)
			if err := os.Remove(filepath.Join(dir, remove)); err != nil {
				t.Fatal(err)
			}
			_, err := ValidateTTS(dir, voiceID)
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), "tts") {
				t.Fatalf("error %q does not mention role tts", err)
			}
		})
	}
}

func TestValidateTTSDataDirIsFile(t *testing.T) {
	dir := t.TempDir()
	voiceID := "en_US-ljspeech-medium"
	createTTSModel(t, dir, voiceID)
	if err := os.RemoveAll(filepath.Join(dir, "espeak-ng-data")); err != nil {
		t.Fatal(err)
	}
	writeModelFile(t, dir, "espeak-ng-data")
	if _, err := ValidateTTS(dir, voiceID); err == nil {
		t.Fatal("expected an error for a data directory that is a file")
	}
}
