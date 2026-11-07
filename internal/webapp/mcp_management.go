package webapp

import (
	"context"
	"net/http"
	"time"
)

func (s *Server) listMCP(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodGet) {
		return
	}
	servers, err := s.config.Store.MCPServers()
	if err != nil {
		apiError(w, 500, err.Error())
		return
	}
	reply(w, 200, servers)
}
func (s *Server) checkMCP(w http.ResponseWriter, r *http.Request) {
	if !method(w, r, http.MethodPost) {
		return
	}
	var input struct {
		ID string `json:"id"`
	}
	if !body(w, r, &input) {
		return
	}
	select {
	case s.checkSlots <- struct{}{}:
		defer func() { <-s.checkSlots }()
	default:
		apiError(w, 429, "connection checks busy; try again shortly")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	result, err := s.config.Store.ProbeMCP(ctx, input.ID)
	if err != nil {
		apiError(w, 400, err.Error())
		return
	}
	reply(w, 200, result)
}
