package keywords_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rwgriffithv/web-deploy-env/speech-server/internal/keywords"
)

const fixtureDir = "../../testdata/kws"

func newCompiler(t *testing.T) *keywords.Compiler {
	t.Helper()
	compiler, err := keywords.NewCompiler(
		filepath.Join(fixtureDir, "bpe.model"),
		filepath.Join(fixtureDir, "tokens.txt"),
	)
	if err != nil {
		t.Fatal(err)
	}
	return compiler
}

func readLines(t *testing.T, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixtureDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func singleKeyword(phrase string) keywords.Profile {
	return keywords.Profile{
		ID:       "interrupt",
		Label:    "Interrupt",
		Purpose:  "interrupt",
		Match:    keywords.MatchStandalone,
		Confirm:  keywords.ConfirmASR,
		Enabled:  true,
		Keywords: []string{phrase},
	}
}

// TestCompileGoldenFixture checks that every phrase shipped in the model's
// keywords_raw.txt compiles to the token sequence in its reference
// keywords.txt. The reference file has no @id/:score/#threshold suffix, so the
// test compares the token prefix.
func TestCompileGoldenFixture(t *testing.T) {
	compiler := newCompiler(t)
	raw := readLines(t, "keywords_raw.txt")
	want := readLines(t, "keywords.txt")
	if len(raw) != len(want) {
		t.Fatalf("fixture has %d phrases but %d reference lines", len(raw), len(want))
	}
	for i, phrase := range raw {
		buffer, err := compiler.Compile(singleKeyword(phrase), 3.0, 0.1)
		if err != nil {
			t.Fatalf("compile %q: %v", phrase, err)
		}
		if buffer.Revision() != 1 {
			t.Fatalf("%q revision = %d, want 1", phrase, buffer.Revision())
		}
		tokens, suffix, ok := strings.Cut(buffer.String(), " @")
		if !ok {
			t.Fatalf("%q compiled line has no keyword id: %q", phrase, buffer.String())
		}
		if tokens != want[i] {
			t.Errorf("%q compiled to %q, want %q", phrase, tokens, want[i])
		}
		if !strings.HasSuffix(suffix, " :3 #0.1") {
			t.Errorf("%q suffix = %q, want score/threshold", phrase, suffix)
		}
	}
}

func TestCompileKnownCommandPhrases(t *testing.T) {
	compiler := newCompiler(t)
	for _, phrase := range []string{"stop", "cancel", "play", "next", "pause", "rewind", "stopwatch"} {
		t.Run(phrase, func(t *testing.T) {
			buffer, err := compiler.Compile(singleKeyword(phrase), 3.0, 0.1)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(buffer.String(), "<unk>") {
				t.Fatalf("%q compiled to <unk>: %q", phrase, buffer.String())
			}
			if !strings.Contains(buffer.String(), " @"+keywords.KeywordID(phrase)+" ") {
				t.Fatalf("%q line lacks its keyword id: %q", phrase, buffer.String())
			}
		})
	}
}

func TestCompileRejectsSeparators(t *testing.T) {
	compiler := newCompiler(t)
	for _, phrase := range []string{"stop/cancel", "stop:cancel", "stop#cancel", "stop@cancel", "stop,cancel"} {
		t.Run(phrase, func(t *testing.T) {
			if _, err := compiler.Compile(singleKeyword(phrase), 3.0, 0.1); !errors.Is(err, keywords.ErrInvalidProfile) {
				t.Fatalf("err = %v, want ErrInvalidProfile", err)
			}
		})
	}
}

func TestCompileBufferRebuild(t *testing.T) {
	compiler := newCompiler(t)
	profile := keywords.Profile{
		ID:       "media",
		Label:    "Media",
		Purpose:  "command",
		Match:    keywords.MatchContains,
		Confirm:  keywords.ConfirmNone,
		Enabled:  true,
		Keywords: []string{"next song", "pause"},
	}
	buffer, err := compiler.Compile(profile, 3.0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	first := buffer.String()
	if strings.Count(first, "/") != 1 {
		t.Fatalf("lines are not joined with one separator: %q", first)
	}
	buffer.Rebuild(2.0, 0.5)
	if buffer.Revision() != 2 {
		t.Fatalf("revision = %d, want 2", buffer.Revision())
	}
	if got := buffer.String(); strings.Contains(got, ":3 #0.1") || !strings.Contains(got, ":2 #0.5") {
		t.Fatalf("rebuild did not apply settings: %q", got)
	}
	if first == buffer.String() {
		t.Fatal("rebuild did not change the buffer")
	}
}

func TestCompileBufferConcurrentReadDuringRebuild(t *testing.T) {
	compiler := newCompiler(t)
	buffer, err := compiler.Compile(singleKeyword("stop"), 3.0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				if buffer.String() == "" || buffer.Revision() == 0 {
					t.Error("read an empty buffer")
					return
				}
			}
		}()
	}
	for range 100 {
		buffer.Rebuild(3.0, 0.1)
	}
	wg.Wait()
	if buffer.Revision() != 101 {
		t.Fatalf("revision = %d, want 101", buffer.Revision())
	}
}
