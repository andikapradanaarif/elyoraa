package usecase

import (
	"context"
	"errors"
	"io/fs"
	"regexp"
	"strings"
)

var modelRange = regexp.MustCompile(`^[0-9a-f]{40}\.{2,3}[0-9a-f]{40}$`)

// Keep model-supplied argv separate from internal, server-built commands.
// An apparently safe path can name an entire directory in either tree.
func (r *crushRepo) modelGit(ctx context.Context, args []string) (string, error) {
	if len(args) == 0 {
		return "", errors.New("git args required")
	}
	switch args[0] {
	case "show":
		if len(args) == 2 {
			rev, path, ok := strings.Cut(args[1], ":")
			if ok && (rev == "HEAD" || reviewSHA.MatchString(rev)) && fs.ValidPath(path) && path != "." && !crushSensitivePath(path) {
				return r.git(ctx, args)
			}
		}
		return "", errors.New("use show SHA:path or show HEAD:path")
	case "diff":
		if len(args) == 4 && modelRange.MatchString(args[1]) && args[2] == "--" {
			path := args[3]
			if !fs.ValidPath(path) || path == "." || crushSensitivePath(path) {
				return "", errors.New("invalid diff path")
			}
			names, err := r.runReadOnlyGit(ctx, []string{"diff", "--no-renames", "--name-only", "-z", args[1], "--", path})
			if err != nil || names != "" && names != path+"\x00" {
				return "", errors.New("expected at most one changed file")
			}
			return r.git(ctx, args)
		}
		if len(args) == 3 && modelRange.MatchString(args[2]) {
			switch args[1] {
			case "--stat", "--numstat", "--name-only", "--name-status":
				return r.git(ctx, args)
			}
		}
		return "", errors.New("use diff BASE...HEAD -- file or diff --stat BASE...HEAD with full commit IDs")
	case "log":
		for _, arg := range args[1:] {
			if arg == "-p" || arg == "--patch" || strings.HasPrefix(arg, "-U") {
				return "", errors.New("log patches are disabled")
			}
		}
		return r.git(ctx, append([]string{"log", "--no-patch"}, args[1:]...))
	case "status", "ls-files", "ls-tree", "rev-parse", "merge-base":
		return r.git(ctx, args)
	default:
		return "", errors.New("git command is not allowed")
	}
}
