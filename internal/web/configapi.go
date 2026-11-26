package web

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"
	"time"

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
}

func (s *Server) configResp(c config.Config) configResponse {
	return configResponse{Config: c, HouseSet: c.HouseSet(), MailPasswordSet: s.Config.MailPasswordSet()}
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
		writeJSON(w, s.configResp(c))
	case http.MethodPut:
		// Requiring JSON forces a CORS preflight, so other web pages cannot change settings.
		if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		old := s.Config.Get()
		req := configRequest{Config: old} // fields missing in the request keep their value
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]interface{}{"errors": []string{s.msg(r, i18n.E("err.web.bad_input_detail", "error", err.Error()))}})
			return
		}
		c := req.Config
		if req.MailPassword != nil && (len(*req.MailPassword) > 200 || strings.ContainsAny(*req.MailPassword, "\r\n\x00")) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]interface{}{"errors": []string{s.msg(r, i18n.E("err.mail.password"))}})
			return
		}
		if err := s.Config.Update(c); err != nil {
			var ve *config.ValidationError
			if errors.As(err, &ve) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				json.NewEncoder(w).Encode(map[string]interface{}{"errors": ve.Messages(s.lang(r))})
				return
			}
			s.httpError(w, r, http.StatusInternalServerError, "err.web.save_failed", "error", err)
			return
		}
		if req.MailPassword != nil {
			if err := s.Config.SetMailPassword(*req.MailPassword); err != nil {
				s.httpError(w, r, http.StatusInternalServerError, "err.web.password_save_failed", "error", err)
				return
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
	}, c.Mail.Recipients, i18n.T(c.Language, "mail.test.subject"),
		i18n.T(c.Language, "mail.test.body", "time", now.Format(i18n.T(c.Language, "fmt.datetime")))+"\n")
	if err != nil {
		fail(http.StatusBadGateway, s.msg(r, err))
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "recipients": c.Mail.Recipients})
}

// dbCheck serves POST /api/db/check {"path": "..."}: is a database file usable at that path?
// An empty path means the default location. Nothing is created or changed.
func (s *Server) dbCheck(w http.ResponseWriter, r *http.Request) {
	if s.Config == nil {
		s.httpError(w, r, http.StatusNotFound, "err.web.no_settings")
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		s.httpError(w, r, http.StatusBadRequest, "err.web.bad_input")
		return
	}
	p := strings.TrimSpace(req.Path)
	if p == "" {
		p = s.Config.DBPath()
	}
	if err := store.CheckWritable(p); err != nil {
		writeJSON(w, map[string]interface{}{"ok": false, "path": p, "error": s.msg(r, err)})
		return
	}
	writeJSON(w, map[string]interface{}{"ok": true, "path": p})
}
