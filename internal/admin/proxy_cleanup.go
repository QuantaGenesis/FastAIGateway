package admin

import (
	"log"
	"net/http"
	"time"

	"fastgateway/internal/store"
)

func (a *Admin) handleGetProxyAutoDelete(w http.ResponseWriter, r *http.Request) {
	rule, err := a.St.ProxyAutoDelete()
	if err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (a *Admin) handleSetProxyAutoDelete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled           *bool `json:"enabled"`
		MinSuccessPercent *int  `json:"min_success_percent"`
	}
	if !jsonBody(w, r, &body) {
		return
	}
	if body.Enabled == nil || body.MinSuccessPercent == nil || *body.MinSuccessPercent < 0 || *body.MinSuccessPercent > 100 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enabled and a whole-number success percentage from 0 to 100 are required"})
		return
	}
	rule := store.ProxyAutoDelete{Enabled: *body.Enabled, MinSuccessPercent: *body.MinSuccessPercent}
	if err := a.St.SetProxyAutoDelete(rule); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rule)
}

func (a *Admin) handleAllowDirectEgress(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad provider id"})
		return
	}
	if err := a.St.AllowDirectEgress(id); err != nil {
		errJSON(w, err)
		return
	}
	if err := a.rebuild(); err != nil {
		errJSON(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// RunProxyAutoDelete runs outside request handlers. If publishing a snapshot
// fails after SQLite commits, retry on the next tick even if the rule is off.
func (a *Admin) RunProxyAutoDelete(stop <-chan struct{}, ticks <-chan time.Time) {
	pending := false
	for {
		select {
		case <-stop:
			return
		case <-ticks:
			if snap := a.Mgr.Load(); snap != nil {
				n, err := a.St.PruneProxies(snap.ProxyConnectionStats)
				if err != nil {
					log.Printf("proxy auto-delete: %v", err)
				} else if n > 0 {
					pending = true
					log.Printf("proxy auto-delete: removed %d", n)
				}
			}
			if pending {
				if err := a.rebuild(); err != nil {
					log.Printf("proxy auto-delete: refresh routing: %v", err)
				} else {
					pending = false
				}
			}
		}
	}
}
