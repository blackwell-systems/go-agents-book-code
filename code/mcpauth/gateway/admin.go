package gateway

import (
	"encoding/json/v2"
	"errors"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/auth"
)

// tag::admin[]

// admin is the operator API. Every change it makes goes in the audit
// log under the operator's name, next to the calls it affects.
//
//	GET    /admin/rules                    the rules
//	PUT    /admin/rules/{id}               add or replace a rule
//	DELETE /admin/rules/{id}               remove a rule
//	PUT    /admin/revocations/{kind}/{id}  revoke a user, agent, or tool
//	DELETE /admin/revocations/{kind}/{id}  lift a revocation
//	GET    /admin/audit                    the audit log
func (g *Gateway) admin() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin/rules", func(w http.ResponseWriter,
		_ *http.Request) {
		writeJSON(w, http.StatusOK, g.cfg.Policy.Rules())
	})
	mux.HandleFunc("PUT /admin/rules/{id}", func(w http.ResponseWriter,
		r *http.Request) {
		var rule Rule
		if !readJSON(w, r, &rule) {
			return
		}
		rule.ID = r.PathValue("id")
		g.change(w, r, "rule.put", rule.ID, g.cfg.Policy.Put(rule))
	})
	mux.HandleFunc("DELETE /admin/rules/{id}", func(w http.ResponseWriter,
		r *http.Request) {
		id := r.PathValue("id")
		g.change(w, r, "rule.delete", id, found(g.cfg.Policy.Delete(id)))
	})
	mux.HandleFunc("PUT /admin/revocations/{kind}/{id}",
		func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Why string `json:"why"`
			}
			if !readJSON(w, r, &body) {
				return
			}
			kind, id := r.PathValue("kind"), r.PathValue("id")
			g.change(w, r, "revoke", kind+":"+id, g.Revoke(kind, id, body.Why))
		})
	mux.HandleFunc("DELETE /admin/revocations/{kind}/{id}",
		func(w http.ResponseWriter, r *http.Request) {
			kind, id := r.PathValue("kind"), r.PathValue("id")
			g.change(w, r, "restore", kind+":"+id,
				found(g.cfg.Policy.Restore(kind, id)))
		})
	mux.HandleFunc("GET /admin/audit", func(w http.ResponseWriter,
		_ *http.Request) {
		writeJSON(w, http.StatusOK, g.cfg.Audit.Entries())
	})
	return mux
}

// end::admin[]

// change answers an admin request that changed, or failed to change,
// what the gateway allows, and logs it either way.
func (g *Gateway) change(w http.ResponseWriter, r *http.Request,
	action, target string, err error) {
	user, agent := who(auth.TokenInfoFromContext(r.Context()))
	e := Entry{User: user, Agent: agent, Action: action, Rule: target,
		Result: "ok"}
	status := http.StatusNoContent
	switch {
	case errors.Is(err, errNotFound):
		e.Result, status = "failed", http.StatusNotFound
	case err != nil:
		e.Result, e.Reason, status = "failed", err.Error(), http.StatusBadRequest
	}
	g.cfg.Audit.Append(e)
	if err != nil {
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	w.WriteHeader(status)
}

var errNotFound = errors.New("not found")

func found(ok bool) error {
	if !ok {
		return errNotFound
	}
	return nil
}

func readJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	err := json.UnmarshalRead(r.Body, into, json.RejectUnknownMembers(true))
	if err != nil {
		writeJSON(w, http.StatusBadRequest,
			map[string]string{"error": "the body isn't the JSON expected"})
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}
