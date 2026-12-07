package coordinator

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/abishekprabakar/tidepool/internal/api"
	"github.com/abishekprabakar/tidepool/internal/logstore"
)

// Request body limits. A submission is a short document. A result carries a
// log of at most api.MaxLogBytes; in JSON one byte can take up to six
// ("\u0001"), so the limit leaves room for the worst case.
const (
	maxSubmitBytes = 1 << 20
	maxResultBytes = 6*api.MaxLogBytes + (64 << 10)
	maxSmallBytes  = 64 << 10

	maxWorkerIDLength = 200
)

// ------------------------------------------------------------ helpers

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	// The status line is already sent; an encoding error here can only mean
	// the client went away.
	_ = json.NewEncoder(w).Encode(value)
}

func writeBadRequest(w http.ResponseWriter, message string) {
	writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Message: message})
}

// writeError maps an error from the store to a response.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, api.ErrNotFound):
		writeJSON(w, http.StatusNotFound, api.ErrorResponse{Code: api.CodeNotFound, Message: err.Error()})
	case errors.Is(err, api.ErrInvalidRequest):
		writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Code: api.CodeInvalidRequest, Message: err.Error()})
	case errors.Is(err, api.ErrLeaseLost):
		writeJSON(w, http.StatusConflict, api.ErrorResponse{
			Code:    api.CodeLeaseLost,
			Message: "the lease is no longer valid; stop working on this job and discard its result",
		})
	default:
		s.logger.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		writeJSON(w, http.StatusInternalServerError, api.ErrorResponse{Message: "internal error"})
	}
}

// readJSON decodes a request body of at most limit bytes into value. Unknown
// fields are an error, so a misspelled field is reported instead of ignored.
// It writes the error response itself and returns false on failure.
func readJSON(w http.ResponseWriter, r *http.Request, limit int64, value any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, api.ErrorResponse{
				Message: fmt.Sprintf("request body is larger than %d bytes", limit),
			})
			return false
		}
		writeBadRequest(w, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

// pathID reads the {id} part of the URL. It writes the error response itself
// and returns false if the id is not a positive number.
func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeBadRequest(w, fmt.Sprintf("%q is not a valid id", r.PathValue("id")))
		return 0, false
	}
	return id, true
}

// ------------------------------------------------------------ health

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Ping(r.Context()); err != nil {
		s.logger.Error("health check: database unreachable", "error", err)
		writeJSON(w, http.StatusServiceUnavailable, api.ErrorResponse{Message: "database unreachable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ------------------------------------------------------------ regressions

func (s *Server) handleSubmit(w http.ResponseWriter, r *http.Request) {
	var spec api.RegressionSpec
	if !readJSON(w, r, maxSubmitBytes, &spec) {
		return
	}
	manifest, err := s.loadManifest()
	if err != nil {
		s.writeError(w, r, fmt.Errorf("load manifest: %w", err))
		return
	}
	if err := spec.Validate(manifest); err != nil {
		writeBadRequest(w, "invalid regression: "+err.Error())
		return
	}

	regressionID, err := s.store.CreateRegression(r.Context(), &spec, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.logger.Info("regression submitted",
		"regression", regressionID, "name", spec.Name, "priority", spec.Priority, "jobs", spec.JobCount(),
		"no_cache", spec.NoCache, "cache_audit_percent", spec.CacheAuditPercent)
	writeJSON(w, http.StatusCreated, api.SubmitResponse{RegressionID: regressionID, Jobs: spec.JobCount()})
}

func (s *Server) handleRegressionStatus(w http.ResponseWriter, r *http.Request) {
	regressionID, ok := pathID(w, r)
	if !ok {
		return
	}
	status, err := s.store.RegressionStatus(r.Context(), regressionID, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *Server) handleListJobs(w http.ResponseWriter, r *http.Request) {
	regressionID, ok := pathID(w, r)
	if !ok {
		return
	}
	jobs, err := s.store.ListJobs(r.Context(), regressionID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	// Every regression has at least one job, so no jobs means no regression.
	if len(jobs) == 0 {
		s.writeError(w, r, fmt.Errorf("regression %d: %w", regressionID, api.ErrNotFound))
		return
	}
	writeJSON(w, http.StatusOK, api.JobList{Jobs: jobs})
}

func (s *Server) handleListAttempts(w http.ResponseWriter, r *http.Request) {
	regressionID, ok := pathID(w, r)
	if !ok {
		return
	}
	// A regression that exists may have no attempts yet, so existence is
	// checked separately.
	if _, err := s.store.RegressionStatus(r.Context(), regressionID, s.now()); err != nil {
		s.writeError(w, r, err)
		return
	}
	attempts, err := s.store.ListAttempts(r.Context(), regressionID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.AttemptList{Attempts: attempts})
}

// ------------------------------------------------------------ jobs

func (s *Server) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID, ok := pathID(w, r)
	if !ok {
		return
	}
	detail, err := s.store.GetJob(r.Context(), jobID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleJobLog(w http.ResponseWriter, r *http.Request) {
	jobID, ok := pathID(w, r)
	if !ok {
		return
	}
	logHash, err := s.store.CompletedLogHash(r.Context(), jobID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	content, err := s.logs.Get(logHash)
	if errors.Is(err, logstore.ErrNotFound) {
		// The database names a log the directory does not have. That is a
		// fault on the server, not a mistake in the request.
		s.writeError(w, r, fmt.Errorf("job %d: log %s is recorded but missing from the log directory", jobID, logHash))
		return
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(content)
}

// ------------------------------------------------------------ workers

func (s *Server) handleClaim(w http.ResponseWriter, r *http.Request) {
	var request api.LeaseRequest
	if !readJSON(w, r, maxSmallBytes, &request) {
		return
	}
	if request.WorkerID == "" || len(request.WorkerID) > maxWorkerIDLength {
		writeBadRequest(w, fmt.Sprintf("worker_id must be 1 to %d characters", maxWorkerIDLength))
		return
	}

	lease, err := s.store.ClaimJob(r.Context(), request.WorkerID, s.now(), s.config.LeaseDuration)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if lease == nil {
		w.WriteHeader(http.StatusNoContent) // the queue is empty
		return
	}
	lease.LeaseSeconds = s.config.LeaseDuration.Seconds()
	lease.HeartbeatSeconds = lease.LeaseSeconds / heartbeatsPerLease
	writeJSON(w, http.StatusOK, lease)
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, r *http.Request) {
	jobID, ok := pathID(w, r)
	if !ok {
		return
	}
	var request api.HeartbeatRequest
	if !readJSON(w, r, maxSmallBytes, &request) {
		return
	}
	err := s.store.Heartbeat(r.Context(), jobID, request.LeaseToken, s.now(), s.config.LeaseDuration)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleCacheLookup answers a worker that asks whether the result of its
// leased job is already known. On a hit the job is finished here and the
// worker has nothing left to do.
func (s *Server) handleCacheLookup(w http.ResponseWriter, r *http.Request) {
	jobID, ok := pathID(w, r)
	if !ok {
		return
	}
	var request api.CacheLookupRequest
	if !readJSON(w, r, maxSmallBytes, &request) {
		return
	}
	response, err := s.store.CheckCache(r.Context(), jobID, request.LeaseToken, request.Environment, s.random, s.now())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.logger.Debug("cache lookup", "job", jobID, "outcome", response.Outcome, "key", response.CacheKey)
	writeJSON(w, http.StatusOK, response)
}

// handleCacheEntry shows what is stored under a cache key, for finding out
// why a job was or was not served from the cache.
func (s *Server) handleCacheEntry(w http.ResponseWriter, r *http.Request) {
	entry, err := s.store.CacheEntry(r.Context(), r.PathValue("key"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (s *Server) handleResult(w http.ResponseWriter, r *http.Request) {
	jobID, ok := pathID(w, r)
	if !ok {
		return
	}
	var report api.ResultReport
	if !readJSON(w, r, maxResultBytes, &report) {
		return
	}
	if err := report.Result.Validate(); err != nil {
		writeBadRequest(w, "invalid result: "+err.Error())
		return
	}
	if len(report.Log) > api.MaxLogBytes {
		writeBadRequest(w, fmt.Sprintf("log is larger than %d bytes", api.MaxLogBytes))
		return
	}

	// The log is stored before the result. If the result is then rejected,
	// the file stays behind unreferenced, which costs disk space but can
	// never make a stored result point at a missing log.
	logHash, err := s.logs.Put([]byte(report.Log))
	if err != nil {
		s.writeError(w, r, err)
		return
	}

	completion, err := s.store.CompleteJob(r.Context(), jobID, report.LeaseToken, report.Result, logHash, s.now())
	if errors.Is(err, api.ErrLeaseLost) {
		s.logger.Warn("result rejected: it came from a lease that is no longer valid", "job", jobID)
	}
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if report.Result.BuildRetries > 0 {
		s.logger.Warn("a model build needed a retry",
			"job", jobID, "build_retries", report.Result.BuildRetries, "status", report.Result.Status)
	}
	if completion.AuditOutcome == api.AuditMismatch {
		// The mismatch is recorded and the entry withdrawn already; this
		// line is for whoever watches the coordinator's log.
		s.logger.Error("cache audit mismatch: a stored result was not reproduced and has been withdrawn",
			"job", jobID, "detail", completion.AuditDetail)
	}
	s.logger.Debug("result recorded", "job", jobID, "status", report.Result.Status)
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}
