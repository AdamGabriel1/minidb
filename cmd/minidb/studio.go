package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"minidb/internal/engine"
	"minidb/internal/studio"
	"minidb/web"
)

const studioAddr = "127.0.0.1:8095"

// runStudio abre o banco e serve a interface só nesta máquina, até Ctrl+C.
func runStudio(path string) (err error) {
	db, err := engine.Open(path, engine.Options{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	ln, err := net.Listen("tcp", studioAddr)
	if err != nil {
		return err
	}
	s := studio.New(db)
	defer s.Close()
	srv := &http.Server{Handler: studioHandler(s), ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	fmt.Printf("studio em http://%s/ (Ctrl+C encerra)\n", studioAddr)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func studioHandler(s *studio.Studio) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(web.Files))
	mux.HandleFunc("GET /api.js", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web.Files, "api-http.js")
	})
	mux.HandleFunc("POST /api/{nome}", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
		if err != nil {
			http.Error(w, "pedido grande demais", http.StatusRequestEntityTooLarge)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(s.Call(r.PathValue("nome"), body))
	})
	return localOnly(mux)
}

// localOnly barra outros sites abertos no navegador: exige Host local (contra
// DNS rebinding) e Origin igual ao Host (contra CSRF).
func localOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			http.Error(w, "acesso permitido só por localhost", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || u.Host != r.Host {
				http.Error(w, "origem não permitida", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
