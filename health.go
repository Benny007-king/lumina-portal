package main

import (
	"context"
	"net/http"
	"sync"
	"time"
)

/*
   /healthz — liveness that also touches the database.

   Supabase pauses a free project after about a week without database activity,
   and a paused project makes the portal fail at startup ("tenant/user ... not
   found"). The keep-alive workflow in the lumina-portal repo calls this every
   two days: it wakes the Render instance and runs a real query, so the project
   never goes idle. The answer is cached for a minute so the public endpoint
   cannot be used to load the database, and it says nothing about the data.
*/

var health struct {
	sync.Mutex
	at  time.Time
	ok  bool
	err string
}

func healthHandler(w http.ResponseWriter, r *http.Request) {
	health.Lock()
	if time.Since(health.at) > time.Minute {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		var n int
		err := pdb.QueryRowContext(ctx, rb("SELECT COUNT(*) FROM meta")).Scan(&n)
		cancel()
		health.at, health.ok, health.err = time.Now(), err == nil, ""
		if err != nil {
			health.err = "database not reachable"
		}
	}
	ok, msg := health.ok, health.err
	health.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	if !ok {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": msg})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "db": "up"})
}
