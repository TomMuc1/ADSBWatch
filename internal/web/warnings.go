package web

import (
	"net/http"
	"path/filepath"
	"slices"

	"adsbwatch/internal/backup"
	"adsbwatch/internal/store"
)

// spaceDTO says how much space is free and how much is needed.
type spaceDTO struct {
	FreeBytes uint64 `json:"free_bytes"`
	NeedBytes uint64 `json:"need_bytes"`
	// Below ReplaceBytes new overflights replace the oldest; Replacing says that it is so. DeletedBefore is the
	// date before which overflights were deleted for that, "" = none yet.
	ReplaceBytes  uint64 `json:"replace_bytes"`
	Replacing     bool   `json:"replacing"`
	DeletedBefore string `json:"deleted_before,omitempty"`
}

// warnings serves GET /api/warnings: what all pages warn of (SPEC 8). It names no paths, so
// it answers in full while the settings are locked, too.
func (s *Server) warnings(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	var out struct {
		Space *spaceDTO `json:"space,omitempty"`
		// Damaged are the names of the damaged databases.
		Damaged []string `json:"damaged,omitempty"`
		// Unusable are the names of those that cannot be opened, read or written now.
		Unusable []string `json:"unusable,omitempty"`
		// Missing are the times (UTC ms) at which a database had gone and was created anew.
		Missing backup.PerFile `json:"missing"`
		// NewVersion is a version newer than the running one, for the dot.
		NewVersion string `json:"new_version,omitempty"`
	}
	if s.Update != nil {
		if i, ok := s.Update.Newer(); ok {
			out.NewVersion = i.Version
		}
	}
	if c := s.checkResult(); c != nil {
		for _, d := range c.Damage {
			out.Damaged = append(out.Damaged, d.Name)
		}
	}
	if s.Unusable != nil {
		for _, name := range s.Unusable() {
			if !slices.Contains(out.Damaged, name) {
				out.Unusable = append(out.Unusable, name)
			}
		}
	}
	if s.BackupState != nil {
		out.Missing = s.BackupState.Load().Missing
	}
	if s.BackupState != nil && s.Config != nil {
		if st := s.BackupState.Load(); st.LowSpace {
			if d := store.Disk(s.Config.DBPath()); d.Error == "" {
				out.Space = &spaceDTO{d.FreeBytes, d.NeedBytes, d.ReplaceBytes, st.KeepSize > 0, st.DeletedBefore}
			}
		}
	}
	writeJSON(w, out)
}

// checkDTO is the result of the monthly check in /api/system.
type checkDTO struct {
	TimeMS int64       `json:"time_ms,omitempty"` // last complete check, 0 = none yet
	Damage []damageDTO `json:"damage"`
}

type damageDTO struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

func (s *Server) checkResult() *checkDTO {
	if s.BackupState == nil || s.Config == nil {
		return nil
	}
	st, path := s.BackupState.Load(), s.Config.DBPath()
	c := &checkDTO{TimeMS: st.Checked, Damage: []damageDTO{}}
	if e := st.Damage.Overflights; e != "" {
		c.Damage = append(c.Damage, damageDTO{filepath.Base(path), e})
	}
	if e := st.Damage.Metrics; e != "" {
		c.Damage = append(c.Damage, damageDTO{filepath.Base(store.MetricsPath(path)), e})
	}
	return c
}
