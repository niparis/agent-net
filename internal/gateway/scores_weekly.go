package gateway

import (
	"net/http"
)

func (g *Gateway) handleScoresWeekly(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.nodeAuthed(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out, err := g.store.ScoresWeekly()
	writeJSON(w, out, err)
}
