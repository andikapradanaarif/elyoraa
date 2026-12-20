package usecase

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"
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
	out.FilesReviewed = slices.DeleteFunc(out.FilesReviewed, p.patchPendingLocked)
	pending := 0
	for path := range p.patches {
		if p.patchPendingLocked(path) {
			pending++
		}
	}
	return max(pending, len(p.offsets))
}

func (p *reviewProgress) patchPendingLocked(path string) bool {
	_, pending := p.offsets[path]
	_, required := p.patches[path]
	return pending || required && !p.completedPatches[path]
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
			out, err := r.git(ctx, args)
			if err == nil && ctx.Err() == nil && sha == p.head {
				storeDelivery(ctx, func() {
					if ctx.Err() == nil {
						p.recordWitness(path, out)
					}
				})
			}
			return out, err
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
	if p.recoveryTargets != nil {
		if _, omitted := p.patches[path]; omitted && !p.recoveryTargets[path] && !p.recoveryTrustedPatches[path] {
			p.mu.Unlock()
			return "", errors.New("path is outside the bounded recovery scope")
		}
	}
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
	return p.diffPageContext(ctx, path, patch, offset)
}

const diffPageBytes = 64 << 10

func (p *reviewProgress) diffPage(path, patch string, offset int64) (string, error) {
	return p.diffPageContext(context.Background(), path, patch, offset)
}

func (p *reviewProgress) diffPageContext(ctx context.Context, path, patch string, offset int64) (string, error) {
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
	session := p.sessionID
	err := p.acceptPage(ctx, session, path, patch, start, end, false)
	p.mu.Unlock()
	if err != nil {
		return "", err
	}
	storeDelivery(ctx, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		_ = p.acceptPage(ctx, session, path, patch, start, end, true)
	})
	page := patch[start:end]
	if end < len(patch) {
		page += fmt.Sprintf("\n[more diff available; repeat with offset=%d]", end)
	}
	return page, nil
}

// Accept delivery only from the live tool session and only for a contiguous
// prefix of the same pinned patch. Caller holds p.mu.
func (p *reviewProgress) acceptPage(ctx context.Context, session uint64, path, patch string, start, end int, commit bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.sessionID != session || p.deadline.IsZero() || time.Now().After(p.deadline) {
		return errors.New("evidence session expired")
	}
	pinned, required := p.patches[path]
	if !required {
		return nil
	}
	if p.recoveryTargets != nil && !p.recoveryTargets[path] && !p.recoveryTrustedPatches[path] {
		return errors.New("path is outside the bounded recovery scope")
	}
	id := sha256.Sum256([]byte(patch))
	if pinned != "" && patch != pinned {
		return errors.New("patch does not match pinned content")
	}
	if prior, ok := p.patchIDs[path]; ok && prior != id {
		return errors.New("diff content changed during review")
	}
	next, pending := p.sessionOffsets[path]
	if !pending {
		return nil
	}
	if start > next {
		return fmt.Errorf("retrieve missing patch bytes at offset %d first", next)
	}
	if commit {
		if end == len(patch) {
			delete(p.sessionOffsets, path)
			delete(p.offsets, path)
			p.completedPatches[path] = true
			if p.sessionDelivered != nil {
				p.sessionDelivered[path] = true
			}
		} else {
			p.sessionOffsets[path] = max(next, end)
		}
		p.patchIDs[path] = id
		p.generation++
	}
	return nil
}

type deliveryKey struct{}

// A tool can attach a receipt to the successful delivery of its MCP response.
// Direct in-process calls have already obtained the result synchronously.
func storeDelivery(ctx context.Context, commit func()) {
	if pending, ok := ctx.Value(deliveryKey{}).(*func()); ok {
		*pending = commit
		return
	}
	commit()
}

// Witnesses hold small excerpts from successful pinned head reads, scoped to
// this call session. They are discarded with the session and never journaled.
func (p *reviewProgress) recordWitness(path, text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.deadline.IsZero() || time.Now().After(p.deadline) || len(p.witnessed) >= 8 || len(text) > 128<<10 {
		return
	}
	if p.witnessed == nil {
		p.witnessed = make(map[string]string)
	}
	p.witnessed[path] = text
}

func (p *reviewProgress) hasDisproofWitness(path, originalPath, excerpt string) bool {
	excerpt = strings.TrimSpace(excerpt)
	if len(excerpt) < 12 || len(excerpt) > 1200 {
		return false
	}
	return strings.Contains(p.witnessed[path], excerpt) || strings.Contains(p.witnessed[originalPath], excerpt)
}
