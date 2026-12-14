package gateway

import (
	"net/http"
)

func (g *Gateway) handleWorkerRotation(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.nodeAuthed(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rotation, err := g.store.WorkerRotation()
	writeJSON(w, rotation, err)
}
