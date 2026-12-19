package usecase

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/andikapradanaarif/elyoraa/internal/domain"
	"github.com/andikapradanaarif/elyoraa/internal/service/github"
)

// Only paths omitted from the prompt need a tool receipt. Generated files
// and metadata-only changes are still part of the manifest audit.
func (p *reviewProgress) requirePatches(pr *github.PRInfo, missing []string) {
	p.patches = make(map[string]string, len(missing))
	for _, path := range missing {
		p.patches[path] = ""
	}
	for _, file := range pr.Files {
		if _, ok := p.patches[file.Path]; !ok {
			continue
		}
		if omitFilePatch(pr, file) || isBinaryFile(file) || file.Additions+file.Deletions == 0 && file.Patch == "" {
			delete(p.patches, file.Path)
			continue
		}
		p.patches[file.Path] = file.Patch
	}
}

// A model can copy the manifest without seeing the diff. Remove unsupported
// coverage claims before generating a partial report.
func (p *reviewProgress) unseen(out *domain.Output) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out.FilesReviewed = slices.DeleteFunc(out.FilesReviewed, func(path string) bool { _, pending := p.offsets[path]; return pending })
	return len(p.offsets)
}

func (p *reviewProgress) isChangedPath(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.paths[path]
	return ok
}

// Do not expose author, blame, commit messages or arbitrary revisions to
// discovery. The regular Git runner still applies its path and flag policy.
func (r *crushRepo) reviewGit(ctx context.Context, args []string, offset int64) (string, error) {
	p := r.progress
	if !reviewSHA.MatchString(p.base) || !reviewSHA.MatchString(p.head) {
		return "", errors.New("missing pinned PR revisions")
	}
	if len(args) == 2 && args[0] == "show" && offset == 0 {
		sha, path, ok := strings.Cut(args[1], ":")
		if ok && (sha == p.base || sha == p.head) && fs.ValidPath(path) && path != "." && !crushSensitivePath(path) {
			return r.git(ctx, args)
		}
	}
	if len(args) != 4 || args[0] != "diff" || args[1] != p.base+"..."+p.head || args[2] != "--" {
		return "", errors.New("fresh review requires diff BASE...HEAD -- path or show SHA:path using the supplied revisions")
	}
	path := args[3]
	if !p.isChangedPath(path) || !fs.ValidPath(path) || path == "." || crushSensitivePath(path) {
		return "", errors.New("invalid diff path")
	}
	p.mu.Lock()
	patch := p.patches[path]
	if p.cachedPath == path {
		patch = p.cachedDiff
	}
	p.mu.Unlock()
	if patch == "" {
		var err error
		patch, err = r.modelGit(ctx, args)
		if err != nil {
			return "", err
		}
		if len(patch) > 1<<20 || !utf8.ValidString(patch) || !strings.HasPrefix(patch, "diff --git ") {
			return "", errors.New("missing or truncated Git diff; report incomplete coverage")
		}
		p.mu.Lock()
		p.cachedPath, p.cachedDiff = path, patch
		p.mu.Unlock()
	}
	return p.diffPage(path, patch, offset)
}

const diffPageBytes = 64 << 10

func (p *reviewProgress) diffPage(path, patch string, offset int64) (string, error) {
	if !utf8.ValidString(patch) {
		return "", errors.New("invalid patch encoding")
	}
	if offset < 0 || offset >= int64(len(patch)) {
		return "", errors.New("invalid patch offset")
	}
	start := int(offset)
	if !utf8.RuneStart(patch[start]) {
		return "", errors.New("offset must align to a UTF-8 character boundary")
	}
	end := min(len(patch), start+diffPageBytes)
	for end > start && end < len(patch) && !utf8.RuneStart(patch[end]) {
		end--
	}
	if end == start {
		return "", errors.New("invalid patch encoding")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if next, required := p.offsets[path]; required {
		if start > next {
			return "", fmt.Errorf("retrieve missing patch bytes at offset %d first", next)
		}
		if end == len(patch) {
			delete(p.offsets, path)
		} else {
			p.offsets[path] = max(next, end)
		}
	}
	page := patch[start:end]
	if end < len(patch) {
		page += fmt.Sprintf("\n[more diff available; repeat with offset=%d]", end)
	}
	return page, nil
}
