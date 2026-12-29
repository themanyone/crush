package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"charm.land/fantasy"
	"github.com/bmatcuk/doublestar/v4"
	"github.com/charmbracelet/crush/internal/config"
	"github.com/charmbracelet/crush/internal/filepathext"
	"github.com/charmbracelet/crush/internal/fsext"
	"github.com/charmbracelet/crush/internal/permission"
)

const GlobToolName = "glob"

//go:embed glob.md.tpl
var globDescriptionTmpl []byte

var globDescriptionTpl = template.Must(
	template.New("globDescription").
		Parse(string(globDescriptionTmpl)),
)

type globDescriptionData struct {
	MaxResults int
}

func globDescription() string {
	return renderTemplate(globDescriptionTpl, globDescriptionData{
		MaxResults: 100,
	})
}

type GlobParams struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path,omitempty" description:"Defaults to the project directory"`
}

type GlobResponseMetadata struct {
	NumberOfFiles int  `json:"number_of_files"`
	Truncated     bool `json:"truncated"`
}

func NewGlobTool(permissions permission.Service, workingDir string, cfg config.ToolGlob) fantasy.AgentTool {
	root := fsext.NewRoot(workingDir)
	return fantasy.NewAgentTool(
		GlobToolName,
		globDescription(),
		func(ctx context.Context, params GlobParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Pattern == "" {
				return fantasy.NewTextErrorResponse("pattern is required"), nil
			}

			searchPath := filepathext.SmartJoin(workingDir, cmp.Or(params.Path, workingDir))

			// Check where the walk starts: a pattern like "../../etc/*" leaves searchPath.
			walkRoot, walkPattern := globWalkRoot(params.Pattern, searchPath)
			realRoot, inside := root.Resolve(walkRoot)
			if !inside {
				granted, err := askOutside(ctx, permissions, permission.CreatePermissionRequest{
					Path:        realRoot,
					ToolCallID:  call.ID,
					ToolName:    GlobToolName,
					Action:      "list",
					Description: "Find files in directory outside working directory: " + realRoot,
					Params:      params,
				})
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !granted {
					return NewPermissionDeniedResponse(), nil
				}
			}

			// Bound the search so a huge or symlink-heavy root (e.g. $HOME
			// or a module cache) fails cleanly instead of pinning the CPU
			// and hanging the agent.
			searchCtx, cancel := context.WithTimeout(ctx, cfg.GetTimeout())
			defer cancel()

			// The locate database answers filesystem-wide searches far faster
			// than walking the tree. Inside the working directory ripgrep keeps
			// the job so .gitignore still applies.
			useLocate := cfg.GetUseLocate() && !inside

			files, truncated, err := globFiles(searchCtx, walkPattern, realRoot, useLocate, 100)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error finding files: %v", err)), nil
			}
			walked := fsext.Root{Lexical: walkRoot, Physical: realRoot}
			for i, file := range files {
				files[i] = walked.Rebase(file)
			}

			var output string
			if len(files) == 0 {
				output = "No files found"
			} else {
				normalizeFilePaths(files)
				output = strings.Join(files, "\n")
				if truncated {
					output += "\n\n(Results are truncated. Consider using a more specific path or pattern.)"
				}
			}

			return fantasy.WithResponseMetadata(
				fantasy.NewTextResponse(output),
				GlobResponseMetadata{
					NumberOfFiles: len(files),
					Truncated:     truncated,
				},
			), nil
		},
	)
}

// globFiles matches walkPattern below walkRoot, as split by globWalkRoot.
// useLocate lets the locate database answer instead of walking walkRoot;
// locate is still free to fail, in which case the walk runs anyway.
func globFiles(ctx context.Context, walkPattern, walkRoot string, useLocate bool, limit int) ([]string, bool, error) {
	if useLocate {
		matches, err := runLocate(ctx, walkPattern, walkRoot, limit)
		if err == nil {
			return matches, len(matches) >= limit && limit > 0, nil
		}
		slog.Warn("Locate execution failed, falling back to ripgrep", "error", err)
	}

	cmdRg := getRgCmd(ctx, walkPattern)
	if cmdRg != nil {
		cmdRg.Dir = walkRoot
		matches, err := runRipgrep(cmdRg, walkRoot, limit)
		if err == nil {
			return matches, len(matches) >= limit && limit > 0, nil
		}
		slog.Warn("Ripgrep execution failed, falling back to doublestar", "error", err)
	}

	return fsext.GlobGitignoreAwareCtx(ctx, walkPattern, walkRoot, limit)
}

// globWalkRoot returns the directory to walk, searchPath joined with the
// pattern's literal directory prefix, and the rest of the pattern to match
// below it; "internal/agent/*.go" walks "internal/agent" for "*.go".
func globWalkRoot(pattern, searchPath string) (string, string) {
	prefix, rest := filepathext.SplitGlobPrefix(pattern)
	if prefix == "" {
		return searchPath, pattern
	}
	return filepath.Join(searchPath, prefix), rest
}

func runRipgrep(cmd *exec.Cmd, searchRoot string, limit int) ([]string, error) {
	// Stream ripgrep's stdout instead of buffering the whole file list.
	// Over a huge root (e.g. $HOME) the full --files listing can be
	// hundreds of MB; reading it all at once and then sorting allocated
	// gigabytes. We read incrementally and stop once we have a bounded
	// pool of candidates.
	//
	// We collect more than `limit` so the shortest-path preference below
	// still has something to choose from, but the pool is capped so memory
	// stays small (a few thousand paths) no matter how large the tree is.
	candidatePool := max(limit*20, 1000)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("ripgrep: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ripgrep: %w", err)
	}

	var matches []string
	reader := bufio.NewReader(stdout)
	for {
		path, err := reader.ReadString(0)
		if len(path) > 0 {
			path = strings.TrimRight(path, "\x00")
			if path != "" {
				absPath := filepathext.SmartJoin(searchRoot, path)
				if !fsext.SkipHidden(absPath) {
					matches = append(matches, absPath)
				}
			}
		}
		if err != nil {
			break // EOF or read error; drain handled by Wait below.
		}
		if len(matches) >= candidatePool {
			// Enough candidates; stop reading and let the process be
			// killed by the command context / Wait. Draining the rest
			// would just buffer paths we are going to discard.
			break
		}
	}

	// Close our end so ripgrep gets SIGPIPE and stops, then reap it.
	_ = stdout.Close()
	waitErr := cmd.Wait()
	if waitErr != nil && len(matches) == 0 {
		if ee, ok := waitErr.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return nil, nil // No matches.
		}
		return nil, fmt.Errorf("ripgrep: %w\n%s", waitErr, stderr.String())
	}

	sort.SliceStable(matches, func(i, j int) bool {
		return len(matches[i]) < len(matches[j])
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

func normalizeFilePaths(paths []string) {
	for i, p := range paths {
		paths[i] = filepath.ToSlash(p)
	}
}

// locatePattern asks locate for walkPattern below walkRoot. locate has no
// notion of "zero directories", so "**/" is dropped, and its "*" spans path
// separators while a pattern with no wildcards matches as a substring: the
// query is a superset of the glob, which runLocate filters back down.
func locatePattern(walkRoot, walkPattern string) string {
	pattern := strings.ReplaceAll(strings.ReplaceAll(walkPattern, "**/", ""), "**", "*")
	root := strings.TrimSuffix(filepath.ToSlash(walkRoot), "/")
	if root == "" {
		return pattern
	}
	return root + "/" + pattern
}

// locateMatch reports whether a locate result is a real match: below
// walkRoot, matching walkPattern as a glob, and not hidden.
func locateMatch(walkRoot, walkPattern, match string) bool {
	rel, err := filepath.Rel(walkRoot, match)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	matched, err := doublestar.Match(walkPattern, filepath.ToSlash(rel))
	if err != nil || !matched {
		return false
	}
	return !fsext.SkipHidden(match)
}

// runLocate answers walkPattern below walkRoot from the locate database,
// which is much quicker than walking a large tree outside the project.
func runLocate(ctx context.Context, walkPattern, walkRoot string, limit int) ([]string, error) {
	bin, err := exec.LookPath("locate")
	if err != nil {
		return nil, fmt.Errorf("locate: %w", err)
	}

	// Cap the raw matches so a broad pattern over "/" cannot dump the whole
	// database into memory. The pool is wider than the limit because the
	// checks below discard most of what locate returns.
	candidatePool := max(limit*20, 1000)
	cmd := exec.CommandContext(ctx, bin,
		"-l", strconv.Itoa(candidatePool), locatePattern(walkRoot, walkPattern))

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("locate: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("locate: %w", err)
	}

	var matches []string
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		match := scanner.Text()
		if match == "" || !locateMatch(walkRoot, walkPattern, match) {
			continue
		}
		// The database is a snapshot, so drop entries that are gone or are
		// directories, which a walk would never report.
		info, err := os.Lstat(match)
		if err != nil || info.IsDir() {
			continue
		}
		matches = append(matches, match)
		if len(matches) >= candidatePool {
			break
		}
	}

	_ = stdout.Close()
	waitErr := cmd.Wait()
	if len(matches) == 0 {
		// A missing or unreadable database also exits 1, so any complaint on
		// stderr is a failure: let the walk answer instead of reporting files
		// that were never searched.
		if stderr.Len() > 0 {
			return nil, fmt.Errorf("locate: %s", strings.TrimSpace(stderr.String()))
		}
		if waitErr != nil {
			// Exit 1 with a quiet stderr means no matches at all.
			if ee, ok := waitErr.(*exec.ExitError); ok && ee.ExitCode() == 1 {
				return nil, nil
			}
			return nil, fmt.Errorf("locate: %w", waitErr)
		}
		return nil, nil
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("locate: %w", err)
	}

	// Shortest paths first, as the ripgrep path does, so the truncation
	// below keeps the closest matches.
	sort.SliceStable(matches, func(i, j int) bool {
		return len(matches[i]) < len(matches[j])
	})

	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}
