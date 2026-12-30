package web

// One backup job at a time (SPEC 8): a download (GET /api/backup) or a restore
// (POST /api/backup/restore). A download may carry a token chosen by the page; its outcome can
// be asked for with GET /api/backup/job, because the browser does not tell the page when
// a download link has finished or failed.

import (
	"net/http"
	"sync"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/i18n"
)

const (
	jobDownload = "download"
	jobRestore  = "restore"

	// Outcomes are kept this long and at most this many.
	jobKeep    = time.Hour
	jobResults = 20
	jobToken   = 40 // longest token
)

// backupJobs is the slot for the one running backup job and the outcomes per token.
type backupJobs struct {
	mu      sync.Mutex
	kind    string // "" = free
	started time.Time
	token   string
	results []jobResult // oldest first
}

type jobResult struct {
	token string
	at    time.Time
	err   error  // nil = done
	note  string // packed, what is to be said about a done one
}

// errBusy is the answer while another job runs.
var errBusy = i18n.E("err.backup.busy")

// validToken reports whether t is 1–40 characters of A–Z, a–z, 0–9.
func validToken(t string) bool {
	if t == "" || len(t) > jobToken {
		return false
	}
	for _, c := range t {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// start takes the slot. When it is taken, errBusy is returned and a token counts as failed
// with it.
func (j *backupJobs) start(kind, token string, now time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.kind != "" {
		j.record(token, now, errBusy)
		return errBusy
	}
	j.kind, j.started, j.token = kind, now, token
	j.drop(token) // a token used again starts afresh
	return nil
}

// finish frees the slot and keeps the outcome of its token (err nil = done).
func (j *backupJobs) finish(now time.Time, err error) { j.finishNote(now, err, "") }

// finishNote is finish with a packed note about what is done.
func (j *backupJobs) finishNote(now time.Time, err error, note string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.record(j.token, now, err)
	if n := len(j.results); j.token != "" && err == nil {
		j.results[n-1].note = note
	}
	j.kind, j.started, j.token = "", time.Time{}, ""
}

// running reports whether the slot is taken.
func (j *backupJobs) running() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.kind != ""
}

// CopiesOnCard reports whether a backup or a restore may have copies of the databases on the card for now.
func (s *Server) CopiesOnCard() bool { return s.jobs.running() || s.pending.any() }

// failed keeps a failure for token without taking the slot.
func (j *backupJobs) failed(token string, now time.Time, err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.record(token, now, err)
}

// record keeps an outcome; the caller holds mu.
func (j *backupJobs) record(token string, now time.Time, err error) {
	if token == "" {
		return
	}
	j.drop(token)
	j.results = append(j.results, jobResult{token: token, at: now, err: err})
	j.expire(now)
}

// drop forgets the outcome of token; the caller holds mu.
func (j *backupJobs) drop(token string) {
	for i, r := range j.results {
		if r.token == token {
			j.results = append(j.results[:i], j.results[i+1:]...)
			return
		}
	}
}

// expire forgets outcomes older than jobKeep and all but the newest jobResults; the caller
// holds mu.
func (j *backupJobs) expire(now time.Time) {
	n := 0
	for n < len(j.results) && (now.Sub(j.results[n].at) > jobKeep || len(j.results)-n > jobResults) {
		n++
	}
	if n > 0 {
		j.results = append([]jobResult(nil), j.results[n:]...)
	}
}

// backupJobDTO is the answer of GET /api/backup/job.
type backupJobDTO struct {
	Running   string `json:"running"` // "download", "restore" or ""
	StartedMS int64  `json:"started_ms,omitempty"`
	// Token is the state of the asked token: running, done, failed or unknown.
	Token string `json:"token"`
	Error string `json:"error,omitempty"`
	Note  string `json:"note,omitempty"` // about a done download, e.g. what it lacks
	// Replaces is what a checked upload, whose id is the token, would replace while it waits.
	Replaces []backup.Kind `json:"replaces,omitempty"`
	// BootMS is the start of this process. Result is what a restore or "Clear" has done at that start.
	BootMS int64      `json:"boot_ms"`
	Result *resultDTO `json:"result,omitempty"`
}

// resultDTO is the outcome of a restore or "Clear".
type resultDTO struct {
	TimeMS   int64         `json:"time_ms"`
	Kinds    []backup.Kind `json:"kinds"`
	Cleared  bool          `json:"cleared"`
	LimitOff bool          `json:"limit_off"`
	// PasswordMissing: the restored settings need a mail password and there is none.
	PasswordMissing bool   `json:"password_missing"`
	Error           string `json:"error,omitempty"`
}

// result is shown for jobKeep.
func (s *Server) result(r *http.Request) *resultDTO {
	x := s.Restored
	if x == nil || s.now().Sub(x.Time) > jobKeep {
		return nil
	}
	out := &resultDTO{TimeMS: x.Time.UnixMilli(), Kinds: x.Kinds, Cleared: x.Cleared, LimitOff: x.LimitOff}
	if x.Err != nil {
		out.Error = s.msg(r, x.Err)
	} else if x.Has(backup.KindSettings) && s.Config != nil {
		out.PasswordMissing = s.Config.Get().Mail.User != "" && !s.Config.MailPasswordSet()
	}
	return out
}

// state describes the slot and token for a reply in lang.
func (j *backupJobs) state(token, lang string, now time.Time) backupJobDTO {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.expire(now)
	out := backupJobDTO{Running: j.kind, Token: "unknown"}
	if j.kind != "" {
		out.StartedMS = j.started.UnixMilli()
	}
	switch {
	case token == "":
	case token == j.token:
		out.Token = "running"
	default:
		for _, r := range j.results {
			if r.token != token {
				continue
			}
			out.Token, out.Note = "done", i18n.Unpack(lang, r.note)
			if r.err != nil {
				out.Token, out.Error = "failed", i18n.Msg(lang, r.err)
			}
		}
	}
	return out
}

// backupJob serves GET /api/backup/job[?token=…]: which job runs since when, and the state
// of the download with this token or of the uploaded backup with this id.
func (s *Server) backupJob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	token := r.URL.Query().Get("token")
	if token != "" && !validToken(token) {
		http.Error(w, "invalid token", http.StatusBadRequest)
		return
	}
	out := s.jobs.state(token, s.lang(r), s.now())
	out.Replaces = s.pending.waiting(token)
	out.BootMS, out.Result = s.Started.UnixMilli(), s.result(r)
	writeJSON(w, out)
}
