package tools

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGlobFilesScopedPrefixMatchesUnscoped(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	mkfile := func(rel string) {
		full := filepath.Join(root, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte("x"), 0o644))
	}
	mkfile("a/b/one.go")
	mkfile("a/b/c/two.go")
	mkfile("a/other.txt")
	mkfile("z/three.go")

	walkRoot, walkPattern := globWalkRoot("a/**/*.go", root)
	require.Equal(t, filepath.Join(root, "a"), walkRoot)
	got, _, err := globFiles(context.Background(), walkPattern, walkRoot, false, 100)
	require.NoError(t, err)
	require.Len(t, got, 2)
	for _, p := range got {
		require.Contains(t, p, filepath.Join("a", "b"))
	}
}

func TestGlobFilesDoesNotFollowSymlinkEscape(t *testing.T) {
	t.Parallel()

	// Build a project dir with a symlink pointing outside it. With symlink
	// following disabled, the glob must not pick up files behind the link.
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "secret.go"), []byte("x"), 0o644))

	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "in.go"), []byte("x"), 0o644))
	link := filepath.Join(project, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	got, _, err := globFiles(context.Background(), "**/*.go", project, false, 100)
	require.NoError(t, err)
	for _, p := range got {
		require.NotContains(t, p, "secret.go", "glob followed a symlink out of the search root")
	}
}

func TestGlobFilesCapsResultsOnLargeTree(t *testing.T) {
	t.Parallel()

	// A tree with far more matches than the limit must still return at
	// most `limit` results and report truncation, regardless of which
	// backend (locate, ripgrep or the doublestar fallback) runs.
	root := t.TempDir()
	for i := range 500 {
		dir := filepath.Join(root, "pkg")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		name := filepath.Join(dir, "file"+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+"_"+string(rune('0'+i%10))+".go")
		require.NoError(t, os.WriteFile(name, []byte("x"), 0o644))
	}

	got, truncated, err := globFiles(context.Background(), "**/*.go", root, false, 10)
	require.NoError(t, err)
	require.LessOrEqual(t, len(got), 10, "must not exceed limit")
	require.True(t, truncated, "should report truncation on an over-limit tree")
}

func TestLocatePattern(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		walkRoot    string
		walkPattern string
		want        string
	}{
		{"plain", "/etc", "*.go", "/etc/*.go"},
		{"zero directories", "/etc", "**/*.go", "/etc/*.go"},
		{"nested doublestar", "/usr/include", "sys/**/stdio.h", "/usr/include/sys/stdio.h"},
		{"trailing doublestar", "/usr", "lib/**", "/usr/lib/*"},
		{"trailing separator", "/etc/", "*.conf", "/etc/*.conf"},
		{"root", "/", "*.go", "*.go"},
		{"no wildcards", "/var/log", "Makefile", "/var/log/Makefile"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, locatePattern(tt.walkRoot, tt.walkPattern))
		})
	}
}

func TestLocateMatch(t *testing.T) {
	t.Parallel()

	root := filepath.Join("srv", "app")
	tests := []struct {
		name        string
		walkPattern string
		match       string
		want        bool
	}{
		{"direct child", "**/*.go", filepath.Join(root, "main.go"), true},
		{"nested", "**/*.go", filepath.Join(root, "pkg", "a.go"), true},
		{"outside root", "**/*.go", filepath.Join("srv", "other", "a.go"), false},
		{"parent escape", "**/*.go", filepath.Join("srv", "a.go"), false},
		{"wrong extension", "**/*.go", filepath.Join(root, "notes.txt"), false},
		{"hidden file", "**/*.go", filepath.Join(root, ".hidden.go"), false},
		{"ignored directory", "**/*.go", filepath.Join(root, "vendor", "a.go"), false},
		{"single star stays in root", "*.go", filepath.Join(root, "main.go"), true},
		{"single star does not cross directories", "*.go", filepath.Join(root, "pkg", "a.go"), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, locateMatch(root, tt.walkPattern, tt.match))
		})
	}
}

// fakeLocate installs a locate replacement that prints the given paths and
// records its arguments next to itself, so runLocate can be tested without
// a database. It returns the directory holding the replacement.
func fakeLocate(t *testing.T, exitCode int, paths ...string) string {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("fake locate needs a POSIX shell")
	}

	bin := t.TempDir()
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > \"$0.args\"\n"
	for _, p := range paths {
		script += "printf '%s\\n' '" + p + "'\n"
	}
	script += "exit " + strconv.Itoa(exitCode) + "\n"

	require.NoError(t, os.WriteFile(filepath.Join(bin, "locate"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return bin
}

func TestRunLocateKeepsMatchesInsideWalkRoot(t *testing.T) {
	root := t.TempDir()
	walkRoot := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(walkRoot, 0o755))

	mkfile := func(rel string) {
		full := filepath.Join(walkRoot, rel)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte("x"), 0o644))
	}
	mkfile("a.go")
	mkfile("deep/b.go")
	mkfile(".hidden.go")
	mkfile("notes.txt")
	require.NoError(t, os.MkdirAll(filepath.Join(walkRoot, "dir.go"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "outside.go"), []byte("x"), 0o644))

	bins := fakeLocate(t, 0,
		filepath.Join(walkRoot, "a.go"),
		filepath.Join(walkRoot, "deep", "b.go"),
		filepath.Join(walkRoot, ".hidden.go"),
		filepath.Join(walkRoot, "notes.txt"),
		filepath.Join(walkRoot, "dir.go"),
		filepath.Join(walkRoot, "gone.go"),
		filepath.Join(root, "outside.go"),
	)

	got, err := runLocate(context.Background(), "**/*.go", walkRoot, 10)
	require.NoError(t, err)
	// Shortest first, and nothing the database carried that is hidden,
	// missing, a directory, outside the walk root, or not a match.
	require.Equal(t, []string{
		filepath.Join(walkRoot, "a.go"),
		filepath.Join(walkRoot, "deep", "b.go"),
	}, got)

	// The query is anchored at the walk root with "**/" collapsed.
	args, err := os.ReadFile(filepath.Join(bins, "locate.args"))
	require.NoError(t, err)
	require.Contains(t, string(args), filepath.ToSlash(walkRoot)+"/*.go")
}

// A locate without a database exits 1 like an empty result set, so the
// complaint on stderr has to turn into a failure and fall back to the walk.
func TestRunLocateFailsWhenDatabaseIsMissing(t *testing.T) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("fake locate needs a POSIX shell")
	}

	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' '/db: No such file or directory' >&2\nexit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "locate"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	_, err := runLocate(context.Background(), "*.go", "/etc", 10)
	require.Error(t, err)
}

func TestGlobFilesFallsBackWhenLocateFails(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.go"), []byte("x"), 0o644))

	bin := fakeLocate(t, 2)

	got, _, err := globFiles(context.Background(), "*.go", root, true, 10)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(root, "a.go")}, got)

	// The fallback still asked locate first, anchored at the walk root.
	args, err := os.ReadFile(filepath.Join(bin, "locate.args"))
	require.NoError(t, err)
	require.Contains(t, string(args), filepath.ToSlash(root)+"/*.go")
}
