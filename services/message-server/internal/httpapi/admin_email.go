package httpapi

import (
	"net/http"

	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/apierr"
	"github.com/rwgriffithv/web-deploy-env/services/message-server/internal/store"
)

func parseStrictLimit(raw string, fallback, max int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	if len(raw) > 6 || (len(raw) > 1 && raw[0] == '0') {
		return 0, apierr.New(400, "invalid_request")
	}
	value := 0
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if ch < '0' || ch > '9' {
			return 0, apierr.New(400, "invalid_request")
		}
		value = value*10 + int(ch-'0')
	}
	if value < 1 || value > max {
		return 0, apierr.New(400, "invalid_request")
	}
	return value, nil
}

func validAdminEmailState(state string) bool {
	switch state {
	case store.EmailStateFailed, store.EmailStateSkipped, store.EmailStatePending,
		store.EmailStateSending, store.EmailStateSent, "all":
		return true
	default:
		return false
	}
}

func adminEmailJobFromStore(job store.EmailJob) adminEmailJob {
	return adminEmailJob{
		ID:            job.ID,
		Purpose:       job.Purpose,
		State:         job.State,
		Attempts:      job.Attempts,
		NextAttemptAt: job.NextAttemptAt,
		CreatedAt:     job.CreatedAt,
		UpdatedAt:     job.UpdatedAt,
		SkipReason:    job.SkipReason,
		LastError:     job.LastError,
		SentAt:        job.SentAt,
	}
}

func (s *Server) adminEmailJobs(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodGet {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	values, err := queryValues(r, "state", "limit", "cursor")
	if err != nil {
		return err
	}
	state := values.Get("state")
	if state == "" {
		state = store.EmailStateFailed
	}
	if !validAdminEmailState(state) {
		return apierr.New(400, "invalid_request")
	}
	limit, err := parseStrictLimit(values.Get("limit"), 20, 100)
	if err != nil {
		return err
	}
	var jobCursor *store.EmailJobCursor
	if raw := values.Get("cursor"); raw != "" {
		jobCursor, err = s.decodeEmailJobsCursor(state, raw)
		if err != nil {
			return err
		}
	}
	jobs, next, err := s.db.ListEmailJobs(r.Context(), store.EmailJobListFilter{
		State:  state,
		Limit:  limit,
		Cursor: jobCursor,
	})
	if err != nil {
		return err
	}
	items := make([]adminEmailJob, 0, len(jobs))
	for _, job := range jobs {
		items = append(items, adminEmailJobFromStore(job))
	}
	response := adminEmailJobsResponse{Jobs: items}
	if next != nil {
		encoded, err := s.encodeEmailJobsCursor(state, *next)
		if err != nil {
			return err
		}
		response.NextCursor = &encoded
	}
	s.writeJSON(w, http.StatusOK, response)
	return nil
}

func (s *Server) adminRetryEmail(w http.ResponseWriter, r *http.Request) error {
	if r.Method != http.MethodPost {
		return apierr.New(404, "not_found")
	}
	if err := s.requireService(r); err != nil {
		return err
	}
	if _, err := queryValues(r); err != nil {
		return err
	}
	if err := requireEmptyBody(w, r); err != nil {
		return err
	}
	id := r.PathValue("job_id")
	if id == "" {
		return apierr.New(404, "not_found")
	}
	if _, err := s.db.RetryFailedEmailJob(r.Context(), id, s.nowUnix()); err != nil {
		return err
	}
	s.writeJSON(w, http.StatusOK, successResponse{Success: true})
	return nil
}
