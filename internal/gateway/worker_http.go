package gateway

// The worker HTTP endpoints. The worker store and coordinator do the work;
// these handlers keep the request shape, the auth check and the event log.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/workers"
)

// writeWorkerSettings writes a settings answer, and maps a refusal to 400.
func writeWorkerSettings(w http.ResponseWriter, v any, err error) {
	if err != nil {
		var wr workers.Rejection
		var gr Rejection
		switch {
		case errors.As(err, &wr):
			http.Error(w, wr.Error(), http.StatusBadRequest)
		case errors.As(err, &gr):
			http.Error(w, gr.Error(), http.StatusBadRequest)
		default:
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (g *Gateway) handleScoresGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.nodeAuthed(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	scores, err := g.store.scores()
	writeJSON(w, scores, err)
}

func (g *Gateway) handleScoresSet(w http.ResponseWriter, r *http.Request) {
	node, ok := g.nodeAuthed(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var q protocol.ScoreSetRequest
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&q) != nil || strings.TrimSpace(q.Model) != q.Model || q.Model == "" || len(q.Model) > 256 || strings.IndexFunc(q.Model, unicode.IsControl) >= 0 || strings.TrimSpace(q.Effort) != q.Effort || len(q.Effort) > 64 || strings.IndexFunc(q.Effort, unicode.IsControl) >= 0 || q.Score != nil && (*q.Score < 0 || *q.Score > 100) {
		http.Error(w, "bad score", http.StatusBadRequest)
		return
	}
	out, err := g.store.setModelScore(q.Model, q.Effort, q.Score, ownerWriteActor(r))
	if err == nil {
		g.store.Event("scores.set", node, "", "", "")
	}
	writeWorkerSettings(w, out, err)
}

func (g *Gateway) handleDifficulty(w http.ResponseWriter, r *http.Request) {
	node, ok := g.nodeAuthed(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		out, err := g.store.difficultyMinimums()
		writeJSON(w, out, err)
		return
	}
	var in map[string]float64
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
		http.Error(w, "bad difficulty settings", http.StatusBadRequest)
		return
	}
	out, err := g.store.workers().SetDifficultyMinimums(in, ownerWriteActor(r))
	if err == nil {
		g.store.Event("difficulty.set", node, "", "", "")
	}
	writeWorkerSettings(w, out, err)
}

func (g *Gateway) handleWorkerProviders(w http.ResponseWriter, r *http.Request) {
	node, ok := g.nodeAuthed(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		out, err := g.store.workerProviders()
		writeJSON(w, out, err)
		return
	}
	var in protocol.WorkerProviders
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil {
		http.Error(w, "bad providers", http.StatusBadRequest)
		return
	}
	out, err := g.store.workers().SetWorkerProviders(in, ownerWriteActor(r))
	if err == nil {
		g.store.Event("worker_providers.set", node, "", "", "")
	}
	writeWorkerSettings(w, out, err)
}

func (g *Gateway) handleProtectedProviders(w http.ResponseWriter, r *http.Request) {
	node, ok := g.nodeAuthed(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		out, err := g.store.protectedProviders()
		writeJSON(w, out, err)
		return
	}
	var in protocol.ProtectedProviders
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in) != nil {
		http.Error(w, "bad protected providers", http.StatusBadRequest)
		return
	}
	out, err := g.store.workers().SetProtectedProviders(in, ownerWriteActor(r))
	if err == nil {
		g.store.Event("protected_providers.set", node, "", "", "")
	}
	writeWorkerSettings(w, out, err)
}

func (g *Gateway) handleWorkerFloors(w http.ResponseWriter, r *http.Request) {
	node, ok := g.nodeAuthed(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet {
		out, err := g.store.workerFloors()
		writeJSON(w, out, err)
		return
	}
	var in protocol.WorkerFloors
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in) != nil {
		http.Error(w, "bad worker floors", http.StatusBadRequest)
		return
	}
	out, err := g.store.workers().SetWorkerFloors(in, ownerWriteActor(r))
	if err == nil {
		g.store.Event("worker_floors.set", node, "", "", "")
	}
	writeWorkerSettings(w, out, err)
}

func (g *Gateway) handlePicker(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.nodeAuthed(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out, err := g.store.PickerAnalysis()
	writeJSON(w, out, err)
}

func (g *Gateway) handleScoresWeekly(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.nodeAuthed(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	out, err := g.store.ScoresWeekly()
	writeJSON(w, out, err)
}

func (g *Gateway) handleWorkerRotation(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.nodeAuthed(r); !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rotation, err := g.store.WorkerRotation()
	writeJSON(w, rotation, err)
}
