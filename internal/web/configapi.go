package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/config"
	"adsbwatch/internal/i18n"
	"adsbwatch/internal/mailer"
	"adsbwatch/internal/store"
)

type configResponse struct {
	config.Config
	HouseSet bool `json:"house_set"`
	// MailPasswordSet tells the UI that a password exists; the password itself is never sent.
	MailPasswordSet bool `json:"mail_password_set"`
	// RestartRequired is set on PUT when a changed value only applies after a restart (web port).
	RestartRequired bool `json:"restart_required,omitempty"`
}

// configRequest is the PUT body: any Config field plus an optional new SMTP password
// (nil = keep the stored one; the password is stored in config.json but never part of Config or this API).
type configRequest struct {
	config.Config
	MailPassword *string `json:"mail_password"`
	// ConfirmDeleteBefore is the date of the question a size limit below the current size is
	// answered with (409).
	ConfirmDeleteBefore string `json:"confirm_delete_before"`
	// Before are the lists the page has loaded, of those it changes: a list counts as a whole and is only replaced if it
	// is still the same.
	Before *listsBefore `json:"before"`
}

type listsBefore struct {
	Rules      *[]config.AlarmRule  `json:"alarm.rules"`
	Push       *[]config.PushTarget `json:"push"`
	Recipients *[]string            `json:"mail.recipients"`
	Only       *[]string            `json:"zone.only"`
	Names      *[]string            `json:"web.names"`
}

// match reports whether the lists the page names are those of c.
func (b *listsBefore) match(c config.Config) bool {
	return b == nil || sameList(b.Rules, c.Alarm.Rules) && sameList(b.Push, c.Push) && sameList(b.Recipients, c.Mail.Recipients) &&
		sameList(b.Only, c.Zone.Only) && sameList(b.Names, c.Web.Names)
}

func sameList[T any](before *[]T, now []T) bool {
	return before == nil || len(*before) == 0 && len(now) == 0 || reflect.DeepEqual(*before, now)
}

var errListsChanged = i18n.E("err.web.lists_changed", "reset", i18n.E("common.reset"))

// readConfigRequest reads a PUT body as changes to old: fields missing in it keep their value.
func readConfigRequest(body []byte, old config.Config) (configRequest, error) {
	req := configRequest{Config: old}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	req.Database.Path = old.Database.Path // only changed in config.json, never from the page
	return req, err
}

// portFree reports whether the service can use port after its next start: nobody else does now.
func portFree(r *http.Request, port int) bool {
	if a, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && a.Port == port {
		return true // our own
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

// refuseConfig answers a PUT with one error.
func (s *Server) refuseConfig(w http.ResponseWriter, r *http.Request, code int, err error) {
	writeJSONStatus(w, code, map[string]interface{}{"errors": []string{s.msg(r, err)}})
}

func (s *Server) configResp(c config.Config) configResponse {
	return configResponse{Config: c, HouseSet: c.HouseSet(), MailPasswordSet: s.Config.MailPasswordSet()}
}

// configProblems serves GET /api/config/problems: what was wrong in config.json at the
// start and is replaced until the settings are saved (SPEC 4). While the settings are
// locked only the number: the messages may name mail addresses.
func (s *Server) configProblems(w http.ResponseWriter, r *http.Request) {
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	problems := s.Config.Problems()
	resp := struct {
		Count    int      `json:"count"`
		Problems []string `json:"problems"`
		Fields   []string `json:"fields"` // the field of each problem, see config.ValidationError
	}{len(problems), []string{}, []string{}}
	if !s.locked(r) {
		ve := &config.ValidationError{Problems: problems}
		resp.Problems, resp.Fields = ve.Messages(s.lang(r)), ve.Fields()
	}
	writeJSON(w, resp)
}

// convertState serves GET /api/figures/convert: what goes on after an update (Work), and whether the conversion
// of the figures of 1.x failed, and why (only when the settings are not locked: the reason may name paths).
func (s *Server) convertState(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	resp := struct {
		Failed     bool   `json:"failed"`
		Error      string `json:"error,omitempty"`
		Converting bool   `json:"converting"`
		Preparing  bool   `json:"preparing"`
		// Jobs is the other work on the databases that goes on.
		Jobs []store.Job `json:"jobs"`
	}{Jobs: s.workJobs()}
	if s.Work != nil {
		resp.Converting, resp.Preparing = s.Work()
	}
	if s.ConvertError != nil {
		if e := s.ConvertError(); e != "" {
			resp.Failed = true
			if !s.locked(r) {
				resp.Error = s.tr(r, e)
			}
		}
	}
	writeJSON(w, resp)
}

// workJobs is Jobs, never nil.
func (s *Server) workJobs() []store.Job {
	if s.Jobs == nil {
		return []store.Job{}
	}
	return s.Jobs()
}

// configAPI serves GET/PUT /api/config.
func (s *Server) configAPI(w http.ResponseWriter, r *http.Request) {
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	switch r.Method {
	case http.MethodGet:
		c := s.Config.Get()
		if s.locked(r) {
			writeJSON(w, lockedConfig(s.configResp(c)))
			return
		}
		writeJSON(w, s.configResp(c))
	case http.MethodPut:
		// Requiring JSON forces a CORS preflight, so other web pages cannot change settings.
		if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			s.refuseConfig(w, r, http.StatusBadRequest, i18n.E("err.web.bad_input_detail", "error", err.Error()))
			return
		}
		old := s.Config.Get()
		req, err := readConfigRequest(body, old)
		var wrongType *json.UnmarshalTypeError
		if errors.As(err, &wrongType) {
			s.refuseConfig(w, r, http.StatusUnprocessableEntity, config.JSONError(err))
			return
		}
		if err != nil {
			s.refuseConfig(w, r, http.StatusBadRequest, i18n.E("err.web.bad_input_detail", "error", err.Error()))
			return
		}
		if req.MailPassword != nil && (len(*req.MailPassword) > 200 || strings.ContainsAny(*req.MailPassword, "\r\n\x00")) {
			s.refuseConfig(w, r, http.StatusUnprocessableEntity, i18n.E("err.mail.password"))
			return
		}
		// Overflights are deleted only after the page has asked, with the date (SPEC 8). Invalid settings
		// are refused below, without a question.
		before := ""
		c := req.Config
		valid := len(c.Validate()) == 0
		if valid && c.Web.Port != old.Web.Port && !portFree(r, c.Web.Port) {
			ve := &config.ValidationError{Problems: []error{i18n.E("err.cfg.web_port_taken", "port", c.Web.Port)}}
			writeJSONStatus(w, http.StatusUnprocessableEntity, map[string]interface{}{"errors": ve.Messages(s.lang(r)), "fields": ve.Fields()})
			return
		}
		if valid && c.Database.MaxGB != old.Database.MaxGB {
			if s.limitAnswered(c.Database.MaxGB, req.ConfirmDeleteBefore) {
				before = req.ConfirmDeleteBefore
			} else if before, err = s.limitCut(old, c); err != nil {
				s.refuseConfig(w, r, http.StatusServiceUnavailable, err)
				return
			}
			// The size changes with every write: a yes to a later date covers an earlier one.
			_, bad := time.Parse("2006-01-02", req.ConfirmDeleteBefore)
			if before != "" && (bad != nil || before > req.ConfirmDeleteBefore) {
				s.limitMu.Lock()
				s.limitAsked = limitQuestion{gb: c.Database.MaxGB, before: before, at: s.now()}
				s.limitMu.Unlock()
				writeJSONStatus(w, http.StatusConflict, map[string]interface{}{"delete_before": before})
				return
			}
			if before != "" {
				before = req.ConfirmDeleteBefore // what the page has shown
			}
		}
		// The request is applied to what the settings are by now: the question can take seconds.
		err = s.Config.Change(func(c *config.Config, pw *string) error {
			old = *c // its lists are used again by now
			now, err := readConfigRequest(body, old)
			if err != nil {
				return err
			}
			if !now.Before.match(s.Config.Get()) {
				return errListsChanged
			}
			if *c = now.Config; now.MailPassword != nil {
				*pw = *now.MailPassword
			} else if *pw != "" && c.Mail.User != "" && !c.Mail.SameAccount(s.Config.Get().Mail) {
				// Who changes the server must know the password, or it would go to any server of a stranger.
				return &config.ValidationError{Problems: []error{i18n.E("err.mail.password_again")}}
			}
			return nil
		})
		var ve *config.ValidationError
		switch {
		case errors.As(err, &ve):
			writeJSONStatus(w, http.StatusUnprocessableEntity, map[string]interface{}{"errors": ve.Messages(s.lang(r)), "fields": ve.Fields()})
			return
		case errors.Is(err, errListsChanged):
			s.refuseConfig(w, r, http.StatusConflict, err)
			return
		case err != nil:
			s.httpError(w, r, http.StatusInternalServerError, "err.web.save_failed", "error", err)
			return
		}
		// The night deletes up to the date of the question. Another limit, or none, takes that back.
		if s.BackupState != nil && req.Database.MaxGB != old.Database.MaxGB {
			if err := s.BackupState.Update(func(st *backup.State) { st.LimitBefore, st.LimitAt = before, s.now().UnixMilli() }); err != nil {
				log.Printf("backup state: %v", err)
			}
		}
		n := s.Config.Get()
		resp := s.configResp(n)
		resp.RestartRequired = n.Web.Port != old.Web.Port
		writeJSON(w, resp)
	default:
		http.Error(w, "GET or PUT only", http.StatusMethodNotAllowed)
	}
}

// mailTest serves POST /api/mail/test: sends a test mail with the saved settings.
func (s *Server) mailTest(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, errs ...string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": false, "errors": errs})
	}
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	// JSON content type forces a CORS preflight, so other web pages cannot trigger mails.
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	c := s.Config.Get()
	if len(c.Mail.Recipients) == 0 {
		fail(http.StatusUnprocessableEntity, s.msg(r, i18n.E("err.mailtest.no_recipient")))
		return
	}
	from := c.Mail.Sender()
	if from == "" {
		fail(http.StatusUnprocessableEntity, s.msg(r, i18n.E("err.mailtest.no_sender")))
		return
	}
	s.mailTestMu.Lock()
	if wait := s.mailTestLast.Add(10 * time.Second).Sub(s.now()); wait > 0 {
		s.mailTestMu.Unlock()
		fail(http.StatusTooManyRequests, s.msg(r, i18n.E("err.mailtest.wait")))
		return
	}
	s.mailTestLast = s.now()
	s.mailTestMu.Unlock()

	send := s.MailSender
	if send == nil {
		send = mailer.Send
	}
	now := s.now()
	err := send(mailer.Settings{
		Server: c.Mail.Server, Port: c.Mail.Port, Security: c.Mail.Security,
		User: c.Mail.User, Password: s.Config.MailPassword(), From: from, Timeout: 30 * time.Second,
	}, c.Mail.Recipients, mailer.Message{
		Subject: i18n.T(c.Language, "mail.test.subject"),
		Text:    i18n.T(c.Language, "mail.test.body", "time", now.In(c.Location()).Format(i18n.T(c.Language, "fmt.datetime"))) + "\n",
	})
	if err != nil {
		fail(http.StatusBadGateway, s.msg(r, err))
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "recipients": c.Mail.Recipients})
}
