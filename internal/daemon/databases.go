package daemon

import (
	"context"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"time"

	"github.com/porto-containers/porto/internal/app"
	"github.com/porto-containers/porto/internal/postgres"
	"github.com/porto-containers/porto/internal/sqnsl"
)

// sqliteStartTimeout covers the first use, which may download the pinned release.
const sqliteStartTimeout = 6 * time.Minute

// configureIntegrations points integrations at installations Porto did not create.
func (s *Server) configureIntegrations(settings app.Settings) {
	if s.sqnsl != nil {
		s.sqnsl.Configure(sqnsl.OptionsFrom(settings))
	}
	if s.killSwitch != nil && s.store != nil {
		s.killSwitch.Configure(settings.KillSwitchPath, filepath.Join(s.store.Directory(), "kill-switch"))
	}
}

func (s *Server) databaseRoutes(mux *http.ServeMux) {
	kubernetes := func(pattern string, handler http.HandlerFunc) {
		mux.HandleFunc(pattern, s.requireRuntime("kubernetes", handler))
	}
	kubernetes("GET /api/databases/postgres", func(w http.ResponseWriter, r *http.Request) {
		value, err := s.postgres.List(r.Context(), r.URL.Query().Get("context"))
		writeKubernetesAdmin(w, value, err)
	})
	kubernetes("POST /api/databases/postgres/operator", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Context string `json:"context"`
		}
		if !decodeRuntimeJSON(w, r, &request) {
			return
		}
		if s.runtimeContext == nil {
			http.Error(w, "daemon operation context is unavailable", http.StatusServiceUnavailable)
			return
		}
		value, err := s.postgres.InstallOperator(s.runtimeContext, request.Context)
		writeKubernetesAdmin(w, value, err)
	})
	kubernetes("POST /api/databases/postgres/clusters", func(w http.ResponseWriter, r *http.Request) {
		var request postgres.CreateRequest
		if !decodeRuntimeJSON(w, r, &request) {
			return
		}
		value, err := s.postgres.Create(r.Context(), request)
		writeKubernetesAdmin(w, value, err)
	})
	const cluster = "/api/databases/postgres/clusters/{namespace}/{name}"
	kubernetes("GET "+cluster+"/connection", func(w http.ResponseWriter, r *http.Request) {
		value, err := s.postgres.Connection(r.Context(), postgresTarget(r), queryBool(r, "reveal"))
		writeKubernetesAdmin(w, value, err)
	})
	for action, hibernated := range map[string]bool{"stop": true, "start": false} {
		kubernetes("POST "+cluster+"/"+action, func(w http.ResponseWriter, r *http.Request) {
			value, err := s.postgres.SetHibernated(r.Context(), postgresTarget(r), hibernated)
			writeKubernetesAdmin(w, value, err)
		})
	}
	kubernetes("DELETE "+cluster, func(w http.ResponseWriter, r *http.Request) {
		target := postgresTarget(r)
		if !confirmsDatabase(w, r, target.Name) {
			return
		}
		writeKubernetesAdmin(w, map[string]string{"status": "deleting"}, s.postgres.Delete(r.Context(), target, queryBool(r, "eraseData")))
	})
	const kept = "/api/databases/postgres/retained/{namespace}/{name}"
	kubernetes("POST "+kept+"/restore", func(w http.ResponseWriter, r *http.Request) {
		value, err := s.postgres.Restore(r.Context(), postgresTarget(r))
		writeKubernetesAdmin(w, value, err)
	})
	kubernetes("DELETE "+kept, func(w http.ResponseWriter, r *http.Request) {
		target := postgresTarget(r)
		if !confirmsDatabase(w, r, target.Name) {
			return
		}
		writeKubernetesAdmin(w, map[string]string{"status": "erased"}, s.postgres.Erase(r.Context(), target))
	})

	mux.HandleFunc("GET /api/databases/sqlite", s.requireSQLite(s.listSQLite))
	mux.HandleFunc("POST /api/databases/sqlite", s.requireSQLite(s.createSQLite))
	mux.HandleFunc("GET /api/databases/sqlite/schema", s.requireSQLite(func(w http.ResponseWriter, r *http.Request) {
		value, err := s.sqnsl.Schema(r.Context(), r.URL.Query().Get("id"))
		writeSQLite(w, http.StatusOK, value, err)
	}))
	mux.HandleFunc("DELETE /api/databases/sqlite/{name}", s.requireSQLite(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		if !confirmsDatabase(w, r, name) {
			return
		}
		writeSQLite(w, http.StatusOK, map[string]string{"status": "deleted"}, s.sqnsl.Delete(r.Context(), name))
	}))
}

func postgresTarget(r *http.Request) postgres.Target {
	return postgres.Target{Context: r.URL.Query().Get("context"), Namespace: r.PathValue("namespace"), Name: r.PathValue("name")}
}

func confirmsDatabase(w http.ResponseWriter, r *http.Request, name string) bool {
	if name != "" && r.URL.Query().Get("confirm") == name {
		return true
	}
	http.Error(w, "confirm must repeat the database name; deletion permanently removes its data", http.StatusBadRequest)
	return false
}

func (s *Server) requireSQLite(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		settings, err := s.store.Settings(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !settings.SQLNotSoLiteEnabled {
			http.Error(w, "sql-not-so-lite integration is disabled; enable it in Settings", http.StatusConflict)
			return
		}
		next(w, r)
	}
}

func (s *Server) listSQLite(w http.ResponseWriter, r *http.Request) {
	projects, err := s.store.ListProjects(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	value, err := s.sqnsl.List(r.Context(), projects)
	writeSQLite(w, http.StatusOK, value, err)
}

func (s *Server) createSQLite(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Name string `json:"name"`
	}
	if !decodeRuntimeJSON(w, r, &request) {
		return
	}
	if !s.beginRuntimeOperation() {
		http.Error(w, "Porto is shutting down; the database was not created", http.StatusServiceUnavailable)
		return
	}
	defer s.endRuntimeOperation()
	ctx, cancel := context.WithTimeout(r.Context(), sqliteStartTimeout)
	defer cancel()
	value, err := s.sqnsl.Create(ctx, request.Name)
	writeSQLite(w, http.StatusCreated, value, err)
}

func writeSQLite(w http.ResponseWriter, status int, value any, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		if !errors.Is(err, context.Canceled) {
			log.Printf("sql-not-so-lite: %v", err)
		}
		http.Error(w, err.Error(), sqnsl.HTTPStatus(err))
		return
	}
	writeJSONStatus(w, status, value)
}
