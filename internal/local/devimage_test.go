package local

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSourceChanged(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	git := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...)
		cmd.Env = append(os.Environ(), env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(path), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	git(nil, "init", "-q")
	write("internal/a.go")
	git(nil, "add", ".")
	git([]string{"GIT_COMMITTER_DATE=2026-01-02T03:04:05Z"}, "commit", "-q", "-m", "code")
	// A newer commit outside the image's sources doesn't count.
	write("docs/readme.md")
	git(nil, "add", ".")
	git([]string{"GIT_COMMITTER_DATE=2026-06-01T00:00:00Z"}, "commit", "-q", "-m", "docs")

	got, err := sourceChanged(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC); !got.Equal(want) {
		t.Fatalf("committed: sourceChanged = %v, want %v", got, want)
	}

	// An uncommitted edit to a source is newer than the commit.
	write("internal/b.go")
	edited := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, "internal/b.go"), edited, edited); err != nil {
		t.Fatal(err)
	}
	if got, err = sourceChanged(ctx, dir); err != nil || !got.Equal(edited) {
		t.Fatalf("edited: sourceChanged = %v, %v, want %v", got, err, edited)
	}
}
