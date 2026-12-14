package models

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeModelFile(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("model"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func createModelFiles(t *testing.T, dir string, names []string) {
	t.Helper()
	for _, name := range names {
		writeModelFile(t, dir, name)
	}
}

// runValidateTable drives one validator over valid, missing, directory, and
// empty-file cases. The error cases all break tokens.txt.
func runValidateTable(t *testing.T, role string,
	validate func(dir string) (Paths, error), required []string) {
	t.Helper()
	cases := []struct {
		name  string
		setup func(t *testing.T, dir string)
		want  string
	}{
		{
			name: "valid",
			setup: func(t *testing.T, dir string) {
				createModelFiles(t, dir, required)
			},
		},
		{
			name: "missing file",
			setup: func(t *testing.T, dir string) {
				for _, name := range required {
					if name == "tokens.txt" {
						continue
					}
					writeModelFile(t, dir, name)
				}
			},
			want: `file "tokens.txt" in directory`,
		},
		{
			name: "directory instead of file",
			setup: func(t *testing.T, dir string) {
				for _, name := range required {
					if name == "tokens.txt" {
						continue
					}
					writeModelFile(t, dir, name)
				}
				if err := os.Mkdir(filepath.Join(dir, "tokens.txt"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
			want: "not a regular file",
		},
		{
			name: "empty file",
			setup: func(t *testing.T, dir string) {
				createModelFiles(t, dir, required)
				if err := os.WriteFile(filepath.Join(dir, "tokens.txt"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			want: "file is empty (0 bytes)",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.setup(t, dir)
			paths, err := validate(dir)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validate(%q) returned error %v, want nil", dir, err)
				}
				if len(paths.Files) != len(required) {
					t.Fatalf("paths.Files has %d entries, want %d", len(paths.Files), len(required))
				}
				for _, name := range required {
					want := filepath.Join(dir, name)
					if got := paths.Files[name]; got != want {
						t.Errorf("paths.Files[%q] = %q, want %q", name, got, want)
					}
				}
				if paths.Dir != dir {
					t.Errorf("paths.Dir = %q, want %q", paths.Dir, dir)
				}
				return
			}
			if err == nil {
				t.Fatalf("validate(%q) succeeded, want error", dir)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
			if !strings.Contains(err.Error(), role) {
				t.Errorf("error %q does not mention role %q", err.Error(), role)
			}
			var fileErr *ModelFileError
			if !errors.As(err, &fileErr) {
				t.Fatalf("error %v does not wrap *ModelFileError", err)
			}
			if fileErr.Name != "tokens.txt" {
				t.Errorf("fileErr.Name = %q, want %q", fileErr.Name, "tokens.txt")
			}
			if fileErr.Role != role {
				t.Errorf("fileErr.Role = %q, want %q", fileErr.Role, role)
			}
			if fileErr.Dir != dir {
				t.Errorf("fileErr.Dir = %q, want %q", fileErr.Dir, dir)
			}
		})
	}
}

func TestValidateKWS(t *testing.T) {
	runValidateTable(t, "kws", ValidateKWS, KWSModelFiles)
}

func TestValidateASR(t *testing.T) {
	runValidateTable(t, "asr", ValidateASR, ASRModelFiles)
}

func TestValidateEmptyDir(t *testing.T) {
	cases := []struct {
		name     string
		role     string
		validate func(dir string) (Paths, error)
	}{
		{"kws", "kws", ValidateKWS},
		{"asr", "asr", ValidateASR},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.validate("")
			if err == nil {
				t.Fatal("expected an error for an empty directory")
			}
			if !strings.Contains(err.Error(), tc.role) {
				t.Errorf("error %q does not mention role %q", err.Error(), tc.role)
			}
		})
	}
}

func TestValidateDirIsFile(t *testing.T) {
	dir := t.TempDir()
	notDir := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, validate := range []func(dir string) (Paths, error){ValidateKWS, ValidateASR} {
		if _, err := validate(notDir); err == nil {
			t.Fatalf("validate(%q) succeeded, want error", notDir)
		}
	}
}
