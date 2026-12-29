package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/andikapradanaarif/elyoraa/internal/repository"
	"github.com/andikapradanaarif/elyoraa/internal/repository/cache"
	"github.com/andikapradanaarif/elyoraa/internal/usecase"
)

// AdminHandler exposes the web console API. Every route except login and
// PIN setup requires a member session; member management additionally
// requires the master admin role.
type AdminHandler struct {
	uc               *usecase.AdminUsecase
	registrar        *usecase.ProjectRegistrar
	store            repository.WebhookStore
	audit            repository.AuditStore
	explicitRegistry bool
	listJobsFn       func(r *http.Request, status, jobType, repo string, pr int) []map[string]any
}

// NewAdmin creates the console handler. A nil usecase means DATABASE_URL is
// unset and every console route answers 404.
func NewAdmin(uc *usecase.AdminUsecase, registrar *usecase.ProjectRegistrar, store repository.WebhookStore, explicitRegistry bool, audits ...repository.AuditStore) *AdminHandler {
	var audit repository.AuditStore
	if len(audits) > 0 {
		audit = audits[0]
	}
	return &AdminHandler{uc: uc, registrar: registrar, store: store, audit: audit, explicitRegistry: explicitRegistry}
}

// RegisterConsole adds the console routes to the mux. listJobs adapts the
// operator job query so the console can filter by status, type, repo and PR.
func (a *AdminHandler) RegisterConsole(mux *http.ServeMux, listJobs func(r *http.Request, status, jobType, repo string, pr int) []map[string]any) {
	a.listJobsFn = listJobs
	mux.HandleFunc("POST /admin/api/auth/login", a.login)
	mux.HandleFunc("POST /admin/api/auth/setup-pin", a.setupPIN)
	mux.HandleFunc("POST /admin/api/auth/logout", a.requireMember(a.logout))
	mux.HandleFunc("GET /admin/api/auth/me", a.requireMember(a.me))
	mux.HandleFunc("GET /admin/api/members", a.requireMember(a.listMembers))
	mux.HandleFunc("POST /admin/api/members", a.requireMaster(a.inviteMember))
	mux.HandleFunc("DELETE /admin/api/members/{id}", a.requireMaster(a.removeMember))
	mux.HandleFunc("GET /admin/api/projects", a.requireMember(a.listProjects))
	mux.HandleFunc("POST /admin/api/projects", a.requireMember(a.addProject))
	mux.HandleFunc("PATCH /admin/api/projects/{owner}/{repo}", a.requireMember(a.updateProject))
	mux.HandleFunc("POST /admin/api/projects/{owner}/{repo}/retry-clone", a.requireMember(a.retryProjectClone))
	mux.HandleFunc("DELETE /admin/api/projects/{owner}/{repo}", a.requireMember(a.removeProject))
	mux.HandleFunc("GET /admin/api/jobs", a.requireMember(a.listJobs))
	mux.HandleFunc("GET /admin/api/activities", a.requireMember(a.activities))
	mux.HandleFunc("GET /admin/api/publications", a.requireMember(a.listPublications))
	mux.HandleFunc("GET /admin/api/publications/{id}", a.requireMember(a.getPublication))
	mux.HandleFunc("GET /admin/api/runs", a.requireMember(a.listRuns))
	mux.HandleFunc("GET /admin/api/runs/{id}", a.requireMember(a.getRun))
	mux.HandleFunc("GET /admin/api/runs/{id}/messages", a.requireMember(a.getRunMessages))
}

type ctxKey string

const (
	memberKey ctxKey = "admin-member"
	tokenKey  ctxKey = "admin-token"
)

func (a *AdminHandler) available(w http.ResponseWriter, r *http.Request) bool {
	if a.uc == nil {
		http.NotFound(w, r)
		return false
	}
	return true
}

func bearerToken(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(auth, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
	}
	return ""
}

// clientIP returns the peer IP, honoring X-Real-IP only when the direct peer
// is a loopback/private-network proxy. X-Forwarded-For is deliberately not
// used: proxy_add_x_forwarded_for appends client-supplied values, so its
// leftmost entry is spoofable unless the edge proxy is configured to strip it.
func clientIP(r *http.Request) string {
	remote := remoteIP(r.RemoteAddr)
	if remote != "" && isTrustedProxyIP(remote) {
		if forwarded, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Real-IP"))); err == nil {
			return forwarded.String()
		}
	}
	return remote
}

func remoteIP(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return ""
	}
	return addr.String()
}

func isTrustedProxyIP(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	return err == nil && (addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast())
}

func (a *AdminHandler) requireMember(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.available(w, r) {
			return
		}
		token := bearerToken(r)
		m, err := a.uc.Authenticate(r.Context(), token)
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="elyoraa-console"`)
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx := context.WithValue(r.Context(), memberKey, m)
		ctx = context.WithValue(ctx, tokenKey, token)
		next(w, r.WithContext(ctx))
	}
}

func (a *AdminHandler) requireMaster(next http.HandlerFunc) http.HandlerFunc {
	return a.requireMember(func(w http.ResponseWriter, r *http.Request) {
		if memberOf(r).Role != "admin" {
			writeErr(w, http.StatusForbidden, "master admin only")
			return
		}
		next(w, r)
	})
}

func memberOf(r *http.Request) repository.AdminMember {
	m, _ := r.Context().Value(memberKey).(repository.AdminMember)
	return m
}

func sessionTokenOf(r *http.Request) string {
	t, _ := r.Context().Value(tokenKey).(string)
	return t
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func memberJSON(m repository.AdminMember) map[string]any {
	return map[string]any{
		"id":         m.ID,
		"email":      m.Email,
		"role":       m.Role,
		"invited_by": m.InvitedBy,
		"created_at": m.CreatedAt,
		"pin_set":    m.PinHash != "",
	}
}

type loginRequest struct {
	Email string `json:"email"`
	PIN   string `json:"pin"`
}

type setupPINRequest struct {
	Email      string `json:"email"`
	SetupToken string `json:"setup_token"`
	PIN        string `json:"pin"`
}

func (a *AdminHandler) login(w http.ResponseWriter, r *http.Request) {
	if !a.available(w, r) {
		return
	}
	var req loginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	token, m, err := a.uc.Login(r.Context(), req.Email, req.PIN, clientIP(r))
	switch {
	case errors.Is(err, usecase.ErrLoginLocked):
		writeErr(w, http.StatusTooManyRequests, "too many failed attempts — try again later")
	case errors.Is(err, usecase.ErrUnknownMember):
		writeErr(w, http.StatusUnauthorized, "unknown email or wrong pin")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "login failed")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"token": token, "member": memberJSON(m)})
	}
}

func (a *AdminHandler) setupPIN(w http.ResponseWriter, r *http.Request) {
	if !a.available(w, r) {
		return
	}
	var req setupPINRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	token, m, err := a.uc.SetupPIN(r.Context(), req.Email, req.SetupToken, req.PIN, clientIP(r))
	switch {
	case errors.Is(err, usecase.ErrInvalidPIN):
		writeErr(w, http.StatusBadRequest, "pin must be exactly 6 digits")
	case errors.Is(err, usecase.ErrLoginLocked):
		writeErr(w, http.StatusTooManyRequests, "too many failed attempts — try again later")
	case errors.Is(err, usecase.ErrInvalidSetupCredentials):
		writeErr(w, http.StatusUnauthorized, "invalid setup credentials")
	case err != nil:
		writeErr(w, http.StatusInternalServerError, "setup failed")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"token": token, "member": memberJSON(m)})
	}
}

func (a *AdminHandler) logout(w http.ResponseWriter, r *http.Request) {
	_ = a.uc.Logout(r.Context(), sessionTokenOf(r))
	w.WriteHeader(http.StatusNoContent)
}

func (a *AdminHandler) me(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"member": memberJSON(memberOf(r))})
}

func (a *AdminHandler) listMembers(w http.ResponseWriter, r *http.Request) {
	members, err := a.uc.Members(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "list failed")
		return
	}
	out := make([]map[string]any, 0, len(members))
	for _, m := range members {
		out = append(out, memberJSON(m))
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": out})
}

func (a *AdminHandler) inviteMember(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	m, setupToken, err := a.uc.Invite(r.Context(), req.Email, memberOf(r).Email)
	if err != nil {
		if errors.Is(err, repository.ErrMemberAlreadyActive) {
			writeErr(w, http.StatusConflict, "member already has a pin")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"member": memberJSON(m), "setup_token": setupToken})
}

func (a *AdminHandler) removeMember(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return
	}
	if id == memberOf(r).ID {
		writeErr(w, http.StatusBadRequest, "cannot remove yourself")
		return
	}
	if err := a.uc.RemoveMember(r.Context(), id); err != nil {
		switch {
		case errors.Is(err, repository.ErrMemberNotFound):
			writeErr(w, http.StatusNotFound, "member not found")
		case errors.Is(err, repository.ErrMemberProtected):
			writeErr(w, http.StatusBadRequest, "admin member cannot be deleted")
		default:
			writeErr(w, http.StatusInternalServerError, "remove failed")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *AdminHandler) listProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := a.registrar.List(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "list failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": projects, "explicit_registry": a.explicitRegistry})
}

func writeProjectError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, repository.ErrProjectNotFound):
		writeErr(w, http.StatusNotFound, "project not found")
	case errors.Is(err, usecase.ErrCloneInProgress), errors.Is(err, usecase.ErrTooManyConcurrentClones), errors.Is(err, cache.ErrActiveWorktrees):
		writeErr(w, http.StatusConflict, err.Error())
	case errors.Is(err, usecase.ErrInvalidRepository):
		writeErr(w, http.StatusBadRequest, err.Error())
	default:
		writeErr(w, http.StatusInternalServerError, "project operation failed")
	}
}

func (a *AdminHandler) addProject(w http.ResponseWriter, r *http.Request) {
	if a.explicitRegistry {
		writeErr(w, http.StatusConflict, "REGISTERED_REPOS is set — manage the registry in the environment instead")
		return
	}
	var req struct {
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	req.Owner, req.Repo = strings.TrimSpace(req.Owner), strings.TrimSpace(req.Repo)
	if err := a.registrar.Register(r.Context(), req.Owner, req.Repo, memberOf(r).Email); err != nil {
		writeProjectError(w, err)
		return
	}
	if !a.registrar.DBBacked() {
		writeJSON(w, http.StatusAccepted, map[string]any{"cloning": true, "repo": req.Owner + "/" + req.Repo})
		return
	}
	project, err := a.registrar.Get(r.Context(), req.Owner, req.Repo)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, project)
}

func (a *AdminHandler) updateProject(w http.ResponseWriter, r *http.Request) {
	if a.explicitRegistry || !a.registrar.DBBacked() {
		writeErr(w, http.StatusNotFound, "project policy requires the database project registry")
		return
	}
	var patch repository.ProjectPatch
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&patch); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid body")
		return
	}
	project, err := a.registrar.UpdatePolicy(r.Context(), r.PathValue("owner"), r.PathValue("repo"), patch)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, project)
}

func (a *AdminHandler) retryProjectClone(w http.ResponseWriter, r *http.Request) {
	if a.explicitRegistry || !a.registrar.DBBacked() {
		writeErr(w, http.StatusNotFound, "retry clone requires the database project registry")
		return
	}
	owner, repo := r.PathValue("owner"), r.PathValue("repo")
	if err := a.registrar.RetryClone(r.Context(), owner, repo); err != nil {
		writeProjectError(w, err)
		return
	}
	project, err := a.registrar.Get(r.Context(), owner, repo)
	if err != nil {
		writeProjectError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, project)
}

func (a *AdminHandler) removeProject(w http.ResponseWriter, r *http.Request) {
	if a.explicitRegistry {
		writeErr(w, http.StatusConflict, "REGISTERED_REPOS is set — manage the registry in the environment instead")
		return
	}
	owner, repo := r.PathValue("owner"), r.PathValue("repo")
	key := owner + "/" + repo
	if err := a.registrar.Remove(r.Context(), owner, repo); err != nil {
		if !a.registrar.DBBacked() && errors.Is(err, cache.ErrRepoNotCloned) && a.registrar.ClearFailed(key) {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if a.registrar.DBBacked() {
			writeProjectError(w, err)
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	a.registrar.ClearFailed(key)
	w.WriteHeader(http.StatusNoContent)
}

// listJobs serves the console's filtered job query.
func (a *AdminHandler) listJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pr, _ := strconv.Atoi(q.Get("pr"))
	jobs := a.listJobsFn(r, q.Get("status"), q.Get("type"), q.Get("repo"), pr)
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

// activityLister is implemented by the Postgres webhook store — the console
// feed is unavailable without DATABASE_URL.
type activityLister interface {
	ListRecent(ctx context.Context, limit int, repo, eventType string) ([]repository.ActivityEntry, error)
}

func (a *AdminHandler) activities(w http.ResponseWriter, r *http.Request) {
	l, ok := a.store.(activityLister)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "activity feed requires DATABASE_URL")
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	entries, err := l.ListRecent(r.Context(), limit, q.Get("repo"), q.Get("type"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"activities": entries})
}

func (a *AdminHandler) auditAvailable(w http.ResponseWriter) bool {
	if a.audit == nil {
		writeErr(w, http.StatusNotImplemented, "audit inspection requires DATABASE_URL")
		return false
	}
	return true
}

func queryInt(q string) int {
	n, _ := strconv.Atoi(q)
	return n
}

func parseAuditID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid id")
		return 0, false
	}
	return id, true
}

// listPublications serves immutable GitHub publication records for console
// inspection. Filters are intentionally the same normalized tokens persisted
// by AuditStore.
func (a *AdminHandler) listPublications(w http.ResponseWriter, r *http.Request) {
	if !a.auditAvailable(w) {
		return
	}
	q := r.URL.Query()
	pubs, err := a.audit.ListPublications(r.Context(), repository.PublicationFilter{
		Repo:          q.Get("repo"),
		SubjectType:   q.Get("subject_type"),
		SubjectNumber: queryInt(q.Get("subject_number")),
		Verdict:       q.Get("verdict"),
		Limit:         queryInt(q.Get("limit")),
		Offset:        queryInt(q.Get("offset")),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"publications": pubs})
}

func (a *AdminHandler) getPublication(w http.ResponseWriter, r *http.Request) {
	if !a.auditAvailable(w) {
		return
	}
	id, ok := parseAuditID(w, r)
	if !ok {
		return
	}
	pub, err := a.audit.GetPublication(r.Context(), id)
	if errors.Is(err, repository.ErrAuditNotFound) {
		writeErr(w, http.StatusNotFound, "publication not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	runs, err := a.audit.ListPublicationRuns(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"publication": pub, "runs": runs})
}

// listRuns serves agent execution metadata. Message payloads are deliberately
// fetched only through the per-run messages endpoint.
func (a *AdminHandler) listRuns(w http.ResponseWriter, r *http.Request) {
	if !a.auditAvailable(w) {
		return
	}
	q := r.URL.Query()
	runs, err := a.audit.ListRuns(r.Context(), repository.AgentRunFilter{
		Repo:          q.Get("repo"),
		SubjectType:   q.Get("subject_type"),
		SubjectNumber: queryInt(q.Get("subject_number")),
		JobKey:        q.Get("job_key"),
		Status:        q.Get("status"),
		Phase:         q.Get("phase"),
		Limit:         queryInt(q.Get("limit")),
		Offset:        queryInt(q.Get("offset")),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (a *AdminHandler) getRun(w http.ResponseWriter, r *http.Request) {
	if !a.auditAvailable(w) {
		return
	}
	id, ok := parseAuditID(w, r)
	if !ok {
		return
	}
	run, err := a.audit.GetRun(r.Context(), id)
	if errors.Is(err, repository.ErrAuditNotFound) {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run})
}

func (a *AdminHandler) getRunMessages(w http.ResponseWriter, r *http.Request) {
	if !a.auditAvailable(w) {
		return
	}
	id, ok := parseAuditID(w, r)
	if !ok {
		return
	}
	run, err := a.audit.GetRun(r.Context(), id)
	if errors.Is(err, repository.ErrAuditNotFound) {
		writeErr(w, http.StatusNotFound, "run not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	messages, err := a.audit.ListRunMessages(r.Context(), id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": run, "messages": messages})
}
