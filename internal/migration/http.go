package migration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash/maphash"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

func NewHandler(config Config, worker *Worker, secret, reviewerToken string) http.Handler {
	return NewRegistryHandler(Registry{strings.ToLower(config.Provider.GitHub): config}, worker, secret, reviewerToken)
}

func NewRegistryHandler(registry Registry, worker *Worker, secret, reviewerToken string) http.Handler {
	return NewAccessHandler(registry, worker, secret, LocalAccess(reviewerToken))
}

func NewAccessHandler(registry Registry, worker *Worker, secret string, access Access) http.Handler {
	return NewScopedHandler(registry, worker, LocalWebhookKey(secret), access)
}

func NewScopedHandler(registry Registry, worker *Worker, keys WebhookKeys, access Access, sources ...netip.Prefix) http.Handler {
	h := handler{registry: registry, worker: worker, keys: keys, access: access,
		webhookSources:  slices.Clone(sources),
		webhookPeerSeed: maphash.MakeSeed(),
		webhookIngress:  &requestBudget{concurrent: 8, perActor: 120, concurrentPerActor: 2},
		webhookBudget:   &requestBudget{concurrent: 8, perMinute: 120, perActor: 60},
		exportBudget:    &requestBudget{concurrent: 2, perMinute: 20, perActor: 6},
		readBudget:      &requestBudget{concurrent: 6, concurrentPerActor: 2, perMinute: 300, perActor: 90}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /webhooks/github", h.webhook)
	mux.HandleFunc("GET /migrations", h.reviewer(h.list))
	mux.HandleFunc("POST /migrations", h.reviewer(h.intake))
	mux.HandleFunc("GET /workspace/migrations", h.reviewer(h.browse))
	mux.HandleFunc("GET /migrations/{id}/evidence", h.reviewer(h.exportEvidence))
	mux.HandleFunc("GET /migrations/{id}", h.reviewer(h.get))
	mux.HandleFunc("GET /migrations/{id}/retirement", h.reviewer(h.retirement))
	mux.HandleFunc("POST /migrations/{id}/retirement", h.reviewer(h.scheduleRetirement))
	mux.HandleFunc("DELETE /migrations/{id}/retirement", h.reviewer(h.scheduleRetirement))
	mux.HandleFunc("GET /migrations/{id}/jobs/{job}/patch", h.reviewer(h.patch))
	mux.HandleFunc("GET /migrations/{id}/jobs/{job}/report", h.reviewer(h.report))
	mux.HandleFunc("GET /migrations/{id}/jobs/{job}/checks", h.reviewer(h.checks))
	mux.HandleFunc("POST /migrations/{id}/jobs/{job}/approve", h.reviewer(h.approve))
	mux.HandleFunc("POST /migrations/{id}/jobs/{job}/retry", h.reviewer(h.retry))
	registerConsole(mux)
	return mux
}

type handler struct {
	registry        Registry
	worker          *Worker
	keys            WebhookKeys
	access          Access
	webhookPeerSeed maphash.Seed
	webhookSources  []netip.Prefix
	webhookIngress  *requestBudget
	webhookBudget   *requestBudget
	exportBudget    *requestBudget
	readBudget      *requestBudget
}

type requestBudget struct {
	mu                 sync.Mutex
	concurrent         int
	perMinute          int
	perActor           int
	concurrentPerActor int
	activeActors       map[string]int
	active             int
	window             time.Time
	total              int
	actors             map[string]int
}

func (b *requestBudget) acquire(w http.ResponseWriter, actor string, now time.Time) bool {
	b.mu.Lock()
	if !now.Before(b.window.Add(time.Minute)) {
		b.window, b.total = now, 0
		clear(b.actors)
	}
	retry := 0
	switch {
	case b.perMinute > 0 && b.total >= b.perMinute || b.perActor > 0 && b.actors[actor] >= b.perActor:
		retry = int((b.window.Add(time.Minute).Sub(now) + time.Second - 1) / time.Second)
	case b.active >= b.concurrent || b.concurrentPerActor > 0 && b.activeActors[actor] >= b.concurrentPerActor:
		retry = 1
	default:
		b.active++
		if b.perMinute > 0 {
			b.total++
		}
		if b.concurrentPerActor > 0 {
			if b.activeActors == nil {
				b.activeActors = make(map[string]int)
			}
			b.activeActors[actor]++
		}
		if b.perActor > 0 {
			if b.actors == nil {
				b.actors = make(map[string]int)
			}
			b.actors[actor]++
		}
	}
	b.mu.Unlock()
	if retry == 0 {
		return true
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	http.Error(w, "request budget exhausted", http.StatusTooManyRequests)
	return false
}

func (b *requestBudget) release(actor string) {
	b.mu.Lock()
	b.active--
	if b.concurrentPerActor > 0 {
		b.activeActors[actor]--
		if b.activeActors[actor] == 0 {
			delete(b.activeActors, actor)
		}
	}
	b.mu.Unlock()
}

func webhookAddress(address string) (netip.Addr, error) {
	host, _, _ := net.SplitHostPort(address)
	ip, err := netip.ParseAddr(host)
	return ip.WithZone("").Unmap(), err
}

func (h handler) webhookPeer(ip netip.Addr) string {
	if ip.Is6() {
		ip = netip.PrefixFrom(ip, 64).Masked().Addr()
	}
	// Bound the number of entries while keeping budgets separate by TCP peer.
	return strconv.FormatUint(maphash.String(h.webhookPeerSeed, ip.String())%2048, 10)
}

func (h handler) verifyWebhook(w http.ResponseWriter, r *http.Request) ([]byte, string) {
	ip, err := webhookAddress(r.RemoteAddr)
	if len(h.webhookSources) > 0 && (err != nil || !slices.ContainsFunc(h.webhookSources, func(prefix netip.Prefix) bool { return prefix.Contains(ip) })) {
		http.Error(w, "webhook source is not allowed", http.StatusForbidden)
		return nil, ""
	}
	prefix, signature, _ := strings.Cut(r.Header.Get("X-Hub-Signature-256"), "=")
	var received [sha256.Size]byte
	if prefix != "sha256" || len(signature) != hex.EncodedLen(len(received)) {
		http.Error(w, "invalid GitHub signature", http.StatusUnauthorized)
		return nil, ""
	}
	if _, err := hex.Decode(received[:], []byte(signature)); err != nil {
		http.Error(w, "invalid GitHub signature", http.StatusUnauthorized)
		return nil, ""
	}
	peer := h.webhookPeer(ip)
	if !h.webhookIngress.acquire(w, peer, time.Now()) {
		return nil, ""
	}
	defer h.webhookIngress.release(peer)
	const maxBody = 2 << 20
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			http.Error(w, "delivery too large", http.StatusRequestEntityTooLarge)
			return nil, ""
		}
		http.Error(w, "invalid delivery", http.StatusBadRequest)
		return nil, ""
	}
	var envelope struct {
		Repository struct {
			FullName string `json:"full_name"`
		}
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		http.Error(w, "invalid GitHub delivery", http.StatusBadRequest)
		return nil, ""
	}
	secret := h.keys.secret(envelope.Repository.FullName)
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if len(secret) == 0 || !hmac.Equal(mac.Sum(nil), received[:]) {
		http.Error(w, "invalid GitHub signature", http.StatusUnauthorized)
		return nil, ""
	}
	return body, strings.ToLower(envelope.Repository.FullName)
}

func (h handler) webhook(w http.ResponseWriter, r *http.Request) {
	body, repository := h.verifyWebhook(w, r)
	if body == nil {
		return
	}
	if !h.webhookBudget.acquire(w, repository, time.Now()) {
		return
	}
	defer h.webhookBudget.release(repository)
	switch event := r.Header.Get("X-GitHub-Event"); event {
	case "push", "check_run":
		h.downstreamWebhook(w, event, body)
		return
	case "pull_request":
	default:
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var event struct {
		Action      string
		Number      int
		PullRequest githubPull `json:"pull_request"`
	}
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "invalid pull request payload", http.StatusBadRequest)
		return
	}
	config, registered := h.registry[repository]
	if !registered ||
		!slices.Contains([]string{"opened", "synchronize", "reopened", "edited"}, event.Action) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	p := Pull{Repository: config.Provider.GitHub, Number: event.Number,
		Base: event.PullRequest.Base.SHA, Head: event.PullRequest.Head.SHA}
	if p.Number <= 0 || !shaPattern.MatchString(p.Head) || !shaPattern.MatchString(p.Base) {
		http.Error(w, "PR number and full base/head SHAs are required", http.StatusBadRequest)
		return
	}
	h.enqueue(w, p, config, "github-webhook")
}

func (h handler) enqueue(w http.ResponseWriter, p Pull, config Config, actor string) {
	p, err := h.bindPolicy(p, config)
	if err != nil {
		fail(w, err)
		return
	}
	id, created, err := h.worker.store.enqueue(p, config, actor)
	if err != nil {
		fail(w, err)
		return
	}
	h.worker.notify()
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
	}
	w.Header().Set("Location", "/migrations/"+id)
	sendJSON(w, status, map[string]any{"id": id, "created": created})
}

func (h handler) list(w http.ResponseWriter, r *http.Request) {
	items, next, ok := h.browsePage(w, r)
	if !ok {
		return
	}
	if next != "" {
		query := r.URL.Query()
		query.Set("cursor", next)
		w.Header().Set("Link", `</migrations?`+query.Encode()+`>; rel="next"`)
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	sendJSON(w, http.StatusOK, ids)
}

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	m, err := h.migration(r, readMetadata)
	if err != nil {
		fail(w, err)
		return
	}
	type view struct {
		Name            string  `json:"name"`
		Status          Status  `json:"status"`
		Revision        string  `json:"revision,omitempty"`
		PatchSHA        string  `json:"patch_sha256,omitempty"`
		PatchedTree     string  `json:"patched_tree,omitempty"`
		Report          string  `json:"report_url,omitempty"`
		Patch           string  `json:"patch_url,omitempty"`
		Draft           string  `json:"draft_url,omitempty"`
		DraftRevision   string  `json:"draft_revision,omitempty"`
		Checks          string  `json:"checks_url,omitempty"`
		Attempts        int     `json:"analysis_attempts"`
		PublishAttempts int     `json:"publish_attempts"`
		Error           string  `json:"error,omitempty"`
		Audit           []Audit `json:"audit"`
	}
	jobs := make([]view, 0, len(m.Jobs))
	policyErr := h.worker.checkPolicy(m)
	for _, job := range m.Jobs {
		v := view{Name: job.Name, Status: job.Status, Revision: job.Revision, PatchSHA: job.PatchSHA, PatchedTree: job.Tree,
			Draft: job.DraftURL, DraftRevision: job.DraftRevision, Attempts: job.Attempts,
			PublishAttempts: job.PublishAttempts, Error: statusReason(job.Status), Audit: job.Audit}
		if job.Error == errPolicyChanged.Error() {
			v.Error = job.Error
		}
		if job.Status == Ready && modelReviewRequired(&job) {
			v.Status, v.Error = Manual, "document association needs independent evidence before approval"
		}
		if errors.Is(policyErr, errPolicyChanged) {
			v.Status, v.Error = Superseded, policyErr.Error()
		}
		path := "/migrations/" + m.ID + "/jobs/" + job.Name
		if policyErr == nil && job.reportPresent {
			v.Report = path + "/report"
		}
		if policyErr == nil && job.patchPresent && job.Tree != "" && !modelReviewRequired(&job) {
			v.Patch = path + "/patch"
		}
		if policyErr == nil && job.DraftURL != "" && job.Target != nil && len(job.Target.Checks) > 0 {
			v.Checks = path + "/checks"
		}
		jobs = append(jobs, v)
	}
	sendJSON(w, http.StatusOK, struct {
		ID                string    `json:"id"`
		Pull              Pull      `json:"pull_request"`
		Created           time.Time `json:"created_at"`
		Jobs              []view    `json:"jobs"`
		RetirementURL     string    `json:"retirement_url"`
		EvidenceExpiredAt time.Time `json:"evidence_expired_at,omitzero"`
	}{m.ID, m.Pull, m.Created, jobs, "/migrations/" + m.ID + "/retirement", m.EvidenceExpiredAt})
}

func (h handler) retirement(w http.ResponseWriter, r *http.Request) {
	m, err := h.migration(r, readRetirement)
	if err != nil {
		fail(w, err)
		return
	}
	if m.Retirement == nil {
		fail(w, errNotFound)
		return
	}
	if errors.Is(h.worker.checkPolicy(m), errPolicyChanged) {
		sendJSON(w, http.StatusOK, &RetirementWatch{State: RetirementSuperseded, Reason: "repository_policy_changed"})
		return
	}
	sendJSON(w, http.StatusOK, m.Retirement)
}

func (h handler) scheduleRetirement(w http.ResponseWriter, r *http.Request) {
	m, err := h.migration(r, readPolicy)
	if err != nil {
		fail(w, err)
		return
	}
	enable := r.Method == http.MethodPost
	if enable {
		if err := h.worker.checkPolicy(m); err != nil {
			fail(w, err)
			return
		}
	}
	if enable && h.worker.github.token == "" {
		http.Error(w, "retirement tracking needs DOCREVIEW_GITHUB_TOKEN", http.StatusServiceUnavailable)
		return
	}
	watch, err := h.worker.store.scheduleRetirement(r.PathValue("id"), enable, time.Now().UTC(), caller(r).name)
	if errors.Is(err, errRetirementNotConfigured) {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	h.worker.notifyRetirements()
	status := http.StatusOK
	if enable {
		status = http.StatusAccepted
	}
	sendJSON(w, status, watch)
}

func statusReason(status Status) string {
	switch status {
	case Failed:
		return "Analysis failed. See the migration service log for details."
	case PublishFailed:
		return "Draft publication failed. See the migration service log for details."
	case Stale:
		return errStale.Error()
	case Superseded:
		return errSuperseded.Error()
	default:
		return ""
	}
}

func (h handler) patch(w http.ResponseWriter, r *http.Request) {
	job, err := h.policyJob(r, readPatch)
	if err != nil {
		fail(w, err)
		return
	}
	if job.Patch == "" || job.Tree == "" {
		fail(w, errNotFound)
		return
	}
	if modelReviewRequired(job) {
		http.Error(w, "document association needs independent evidence before exposing a patch", http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "text/x-diff; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename="+job.Name+".patch")
	io.WriteString(w, job.Patch)
}

func (h handler) report(w http.ResponseWriter, r *http.Request) {
	job, err := h.policyJob(r, readReport)
	if err != nil {
		fail(w, err)
		return
	}
	if len(job.Report) == 0 {
		fail(w, errNotFound)
		return
	}
	sendJSON(w, http.StatusOK, job.Report)
}

func (h handler) checks(w http.ResponseWriter, r *http.Request) {
	job, err := h.policyJob(r, readPolicy)
	if err != nil {
		fail(w, err)
		return
	}
	if job.DraftURL == "" || job.Target == nil {
		fail(w, errNotFound)
		return
	}
	if h.worker.publisher == nil {
		fail(w, errPublishUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result, err := h.worker.publisher.draftValidation(context.WithValue(ctx, operatorKey{}, caller(r).name), job)
	if err != nil {
		if errors.Is(err, errConflict) || errors.Is(err, errLookupLimited) {
			fail(w, err)
		} else {
			slog.Warn("could not read downstream checks", "job", job.Name, "error", err)
			http.Error(w, "downstream checks unavailable", http.StatusBadGateway)
		}
		return
	}
	sendJSON(w, http.StatusOK, result)
}

func (h handler) approve(w http.ResponseWriter, r *http.Request) {
	job, err := h.policyJob(r, readMetadata)
	if err != nil {
		fail(w, err)
		return
	}
	if modelReviewRequired(job) {
		http.Error(w, "document association needs independent evidence before approval", http.StatusConflict)
		return
	}
	var request struct {
		Revision string `json:"revision"`
		PatchSHA string `json:"patch_sha256"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF ||
		!shaPattern.MatchString(request.Revision) || !idPattern.MatchString(request.PatchSHA) {
		http.Error(w, "approval requires revision and patch_sha256", http.StatusBadRequest)
		return
	}
	err = h.worker.store.edit(r.PathValue("id"), r.PathValue("job"), func(job *Job) error {
		if modelReviewRequired(job) {
			return errConflict
		}
		if job.Revision != request.Revision || job.PatchSHA != request.PatchSHA {
			return errConflict
		}
		switch job.Status {
		case Approved, PublishQueued, Publishing, PublishFailed, Published:
			return nil
		case Ready:
			note := "reviewer approved " + job.PatchSHA + " at " + job.Revision
			if job.Target == nil || job.Target.GitHub == "" {
				job.transition(Approved, note)
			} else {
				if h.worker.publisher == nil {
					return errPublishUnavailable
				}
				job.transition(PublishQueued, note)
			}
			job.Audit[len(job.Audit)-1].Actor = caller(r).name
			return nil
		default:
			return errConflict
		}
	})
	h.actionResult(w, err)
}

func (h handler) retry(w http.ResponseWriter, r *http.Request) {
	if _, err := h.policyJob(r, readPolicy); err != nil {
		fail(w, err)
		return
	}
	err := h.worker.store.edit(r.PathValue("id"), r.PathValue("job"), func(job *Job) error {
		switch job.Status {
		case Failed:
			job.Patch, job.PatchSHA, job.Tree, job.Report = "", "", "", nil
			job.transition(Queued, "reviewer requested analysis retry")
		case Stale:
			job.Revision, job.Patch, job.PatchSHA, job.Tree, job.Report = "", "", "", "", nil
			job.transition(Queued, "reviewer requested analysis of the current downstream revision")
		case PublishFailed:
			if h.worker.publisher == nil {
				return errPublishUnavailable
			}
			job.transition(PublishQueued, "reviewer requested publication retry")
		default:
			return errConflict
		}
		job.Audit[len(job.Audit)-1].Actor = caller(r).name
		job.Error = ""
		return nil
	})
	h.actionResult(w, err)
}

func (h handler) policyJob(r *http.Request, view snapshotRead) (*Job, error) {
	m, err := h.migration(r, view)
	if err != nil {
		return nil, err
	}
	if err := h.worker.checkPolicy(m); err != nil {
		return nil, err
	}
	return m.job(r.PathValue("job"))
}

func (h handler) actionResult(w http.ResponseWriter, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	h.worker.notify()
	w.WriteHeader(http.StatusAccepted)
}

var errPublishUnavailable = errors.New("GitHub publication is unavailable; configure DOCREVIEW_GITHUB_TOKEN")

func fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, errConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errSnapshotTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, errEvidenceStorageFull):
		http.Error(w, err.Error(), http.StatusInsufficientStorage)
	case errors.Is(err, errAtCapacity):
		w.Header().Set("Retry-After", "3600")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case errors.Is(err, errLookupLimited):
		w.Header().Set("Retry-After", "60")
		http.Error(w, err.Error(), http.StatusTooManyRequests)
	case errors.Is(err, errPublishUnavailable):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		slog.Error("migration request failed", "error", err)
		http.Error(w, "migration state unavailable", http.StatusInternalServerError)
	}
}

func sendJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("write migration response", "error", err)
	}
}
