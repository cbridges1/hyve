package local

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// imageSources are the checkout's paths that go into hyve's image, so a
// change to anything else (docs, images) doesn't make it stale.
var imageSources = []string{"main.go", "cmd", "internal", "deploy", "ui", "go.mod", "go.sum", "Dockerfile"}

// checkout is the source tree this binary was built from, when it's a
// build from source on this machine: "" otherwise (a release is built with
// -trimpath, so its paths aren't absolute).
func checkout() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(file) {
		return ""
	}
	dir := filepath.Dir(filepath.Dir(filepath.Dir(file))) // internal/local/devimage.go
	if _, err := os.Stat(filepath.Join(dir, "go.mod")); err != nil {
		return ""
	}
	return dir
}

// sourceChanged is when the image's sources last changed in dir: their
// last commit, or a newer uncommitted edit.
func sourceChanged(ctx context.Context, dir string) (time.Time, error) {
	args := append([]string{"-C", dir, "log", "-1", "--format=%cI", "--"}, imageSources...)
	out, err := run(ctx, "git", args...)
	if err != nil {
		return time.Time{}, err
	}
	latest, err := time.Parse(time.RFC3339, strings.TrimSpace(out))
	if err != nil {
		return time.Time{}, err
	}
	args = append([]string{"-C", dir, "status", "--porcelain", "--untracked-files=all", "--"}, imageSources...)
	out, err = run(ctx, "git", args...)
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		path := line[3:]
		if _, to, ok := strings.Cut(path, " -> "); ok {
			path = to
		}
		if st, err := os.Stat(filepath.Join(dir, strings.Trim(path, `"`))); err == nil && st.ModTime().After(latest) {
			latest = st.ModTime()
		}
	}
	return latest, nil
}

// staleDevImage warns when image, built from this checkout, is older than
// the checkout's sources: the chart this binary installs may then pass the
// image's hyve flags it doesn't know, and its pods crash. It only warns,
// since it can't tell a change that matters from one that doesn't. Any
// error just skips the check.
func staleDevImage(ctx context.Context, image string) string {
	dir := checkout()
	if dir == "" {
		return ""
	}
	out, err := run(ctx, "docker", "image", "inspect", image, "--format", "{{.Created}}")
	if err != nil {
		return ""
	}
	built, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(out))
	if err != nil {
		return ""
	}
	changed, err := sourceChanged(ctx, dir)
	if err != nil || !changed.After(built) {
		return ""
	}
	return fmt.Sprintf("Warning: %s was built %s, before the last change to the source in %s (%s).\n"+
		"  This hyve may install flags the image doesn't know. Rebuild it with 'task image' (docker build -t %s .).",
		image, built.Local().Format("Jan 2 15:04"), dir, changed.Local().Format("Jan 2 15:04"), image)
}
