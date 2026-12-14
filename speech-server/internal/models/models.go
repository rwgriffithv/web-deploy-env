// Package models validates the required speech-server model files for the
// KWS and ASR model sets. It never loads models; model loading belongs to the
// recognizer and keyword packages.
//
// There is deliberately no TTS model validation: TTS names are pinned in the
// Phase 2/B13 addendum.
package models

import (
	"fmt"
	"os"
	"path/filepath"
)

// KWSModelFiles lists the required KWS model files in the KWS model
// directory.
var KWSModelFiles = []string{
	"bpe.model",
	"tokens.txt",
	"encoder-epoch-12-avg-2-chunk-16-left-64.int8.onnx",
	"decoder-epoch-12-avg-2-chunk-16-left-64.onnx",
	"joiner-epoch-12-avg-2-chunk-16-left-64.int8.onnx",
}

// ASRModelFiles lists the required ASR model files in the ASR model
// directory.
var ASRModelFiles = []string{
	"tokens.txt",
	"encoder-epoch-99-avg-1.int8.onnx",
	"decoder-epoch-99-avg-1.onnx",
	"joiner-epoch-99-avg-1.int8.onnx",
}

// Paths is the validated layout of one model set: the absolute model
// directory and the absolute path of every required file.
type Paths struct {
	// Dir is the absolute model directory.
	Dir string
	// Files maps each required file name to its absolute path.
	Files map[string]string
}

// ModelFileError reports a required model file that is missing, is not a
// regular file, or is empty.
type ModelFileError struct {
	// Role is the model set the file belongs to: "kws" or "asr".
	Role string
	// Dir is the absolute model directory containing the file.
	Dir string
	// Name is the required file name.
	Name string
	// Reason describes the failure.
	Reason string
}

// Error implements the error interface. The message carries the model role,
// directory, and file name so callers can locate the failing file.
func (e *ModelFileError) Error() string {
	return fmt.Sprintf("model role %s: file %q in directory %q: %s",
		e.Role, e.Name, e.Dir, e.Reason)
}

// ValidateKWS validates the KWS model directory and returns the absolute
// paths of the required KWS model files.
func ValidateKWS(dir string) (Paths, error) {
	return validateModelSet("kws", dir, KWSModelFiles)
}

// ValidateASR validates the ASR model directory and returns the absolute
// paths of the required ASR model files.
func ValidateASR(dir string) (Paths, error) {
	return validateModelSet("asr", dir, ASRModelFiles)
}

// validateModelSet rejects an empty or non-directory argument, then checks
// that every required file exists as a regular, non-empty file. It returns
// the absolute directory and the joined absolute path of each required file.
func validateModelSet(role, dir string, required []string) (Paths, error) {
	if dir == "" {
		return Paths{}, fmt.Errorf("model role %s: directory is empty", role)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return Paths{}, fmt.Errorf("model role %s: directory %s: %v", role, dir, err)
	}
	if !info.IsDir() {
		return Paths{}, fmt.Errorf("model role %s: directory %s is not a directory", role, dir)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return Paths{}, fmt.Errorf("model role %s: directory %s: %v", role, dir, err)
	}
	paths := Paths{Dir: absDir, Files: make(map[string]string, len(required))}
	for _, name := range required {
		path := filepath.Join(absDir, name)
		if err := validateModelFile(role, absDir, name, path); err != nil {
			return Paths{}, err
		}
		paths.Files[name] = path
	}
	return paths, nil
}

// validateModelFile checks that the required file exists, is a regular
// file, and is non-empty.
func validateModelFile(role, dir, name, path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return &ModelFileError{Role: role, Dir: dir, Name: name, Reason: err.Error()}
	}
	if !info.Mode().IsRegular() {
		if info.IsDir() {
			return &ModelFileError{Role: role, Dir: dir, Name: name,
				Reason: fmt.Sprintf("not a regular file: %s is a directory", path)}
		}
		return &ModelFileError{Role: role, Dir: dir, Name: name,
			Reason: fmt.Sprintf("not a regular file: mode is %s", info.Mode())}
	}
	if info.Size() == 0 {
		return &ModelFileError{Role: role, Dir: dir, Name: name, Reason: "file is empty (0 bytes)"}
	}
	return nil
}
