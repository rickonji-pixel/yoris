package sandbox

import (
	"encoding/json"
	"io"
	"net/http"

	toolspec "e.coding.net/xverse-git/rickon-self/yoris/internal/tool"
)

func (e *Server) sandboxSessionHTTP(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Action   string `json:"action"`
		Session  string `json:"session,omitempty"`
		Identity string `json:"identity"`
		Instance string `json:"instance"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil || toolspec.DecodeStrict(data, &q) != nil || q.Identity != e.info.Identity || q.Instance != e.info.Instance {
		http.Error(w, "invalid session binding", 400)
		return
	}
	switch q.Action {
	case "open":
		id, err := e.sandbox.open(r.Context())
		if err != nil {
			http.Error(w, err.Error(), 503)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"session": id})
	case "close":
		if err := e.sandbox.closeSession(q.Session); err != nil {
			http.Error(w, "sandbox stop not confirmed: "+err.Error(), 503)
			return
		}
		json.NewEncoder(w).Encode(map[string]bool{"closed": true})
	default:
		http.Error(w, "unknown session operation", 400)
	}
}
