package web

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
)

func (s *Server) handleAvatar(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" || len(id) > 128 {
		http.NotFound(w, r)
		return
	}
	resp, err := s.hem.Send(&Request{Verb: "show", Noun: "avatar", Args: []string{id}})
	if err != nil || resp.Status != "ok" {
		http.Error(w, "avatar unavailable", http.StatusBadGateway)
		return
	}
	var result struct {
		Photo string `json:"photo"`
	}
	if err := json.Unmarshal(resp.Data, &result); err != nil {
		http.Error(w, "invalid avatar response", http.StatusBadGateway)
		return
	}
	if result.Photo == "" {
		http.NotFound(w, r)
		return
	}
	encoded, ok := strings.CutPrefix(result.Photo, "data:image/png;base64,")
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil {
		http.Error(w, "invalid avatar response", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	w.Header().Set("Cache-Control", "private, max-age=60")
	if _, err := w.Write(raw); err != nil {
		s.vlog.Printf("write avatar response: %v", err)
	}
}
