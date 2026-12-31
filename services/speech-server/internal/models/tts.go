package models

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// TTSPaths is the validated layout of the TTS model set.
type TTSPaths struct {
	// Dir is the absolute model directory.
	Dir string
	// VoiceID is the validated Piper voice identifier.
	VoiceID string
	// Model is the ONNX model file.
	Model string
	// Config is the ONNX JSON metadata file.
	Config string
	// Tokens is the phoneme token table.
	Tokens string
	// DataDir is the espeak-ng-data directory used by the phonemizer.
	DataDir string
}

// ValidateTTS validates the TTS model directory and the voice-specific files.
// The voice ID is a path component, never a path: it must not contain
// separators, NUL, or a traversal segment.
func ValidateTTS(dir, voiceID string) (TTSPaths, error) {
	voiceID = strings.TrimSpace(voiceID)
	if voiceID == "" {
		return TTSPaths{}, fmt.Errorf("model role tts: voice id is empty")
	}
	if voiceID != filepath.Base(voiceID) || voiceID == "." || voiceID == ".." ||
		strings.ContainsAny(voiceID, `/\`+"\x00") {
		return TTSPaths{}, fmt.Errorf("model role tts: invalid voice id %q", voiceID)
	}
	if dir == "" {
		return TTSPaths{}, fmt.Errorf("model role tts: directory is empty")
	}
	info, err := os.Stat(dir)
	if err != nil {
		return TTSPaths{}, fmt.Errorf("model role tts: directory %s: %v", dir, err)
	}
	if !info.IsDir() {
		return TTSPaths{}, fmt.Errorf("model role tts: directory %s is not a directory", dir)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return TTSPaths{}, fmt.Errorf("model role tts: directory %s: %v", dir, err)
	}
	paths := TTSPaths{
		Dir:     absDir,
		VoiceID: voiceID,
		Model:   filepath.Join(absDir, voiceID+".onnx"),
		Config:  filepath.Join(absDir, voiceID+".onnx.json"),
		Tokens:  filepath.Join(absDir, "tokens.txt"),
		DataDir: filepath.Join(absDir, "espeak-ng-data"),
	}
	for _, required := range []struct {
		name string
		path string
	}{
		{voiceID + ".onnx", paths.Model},
		{voiceID + ".onnx.json", paths.Config},
		{"tokens.txt", paths.Tokens},
		{"espeak-ng-data/phontab", filepath.Join(paths.DataDir, "phontab")},
	} {
		if err := validateModelFile("tts", absDir, required.name, required.path); err != nil {
			return TTSPaths{}, err
		}
	}
	dataInfo, err := os.Stat(paths.DataDir)
	if err != nil || !dataInfo.IsDir() {
		return TTSPaths{}, &ModelFileError{
			Role: "tts", Dir: absDir, Name: "espeak-ng-data",
			Reason: "not a readable directory",
		}
	}
	return paths, nil
}
