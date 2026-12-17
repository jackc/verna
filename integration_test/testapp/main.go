package main

import (
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--record-job" {
		if len(os.Args) != 3 {
			fmt.Fprintln(os.Stderr, "--record-job requires one argument")
			os.Exit(2)
		}
		exe, err := os.Executable()
		if err != nil {
			panic(err)
		}
		cwd, err := os.Getwd()
		if err != nil {
			panic(err)
		}
		cwd, err = filepath.EvalSymlinks(cwd)
		if err != nil {
			panic(err)
		}
		data := fmt.Sprintf("%s\n%s\nPORT=%s\n%s\n%s\n", exe, cwd, os.Getenv("PORT"), os.Getenv("FOO"), os.Args[2])
		if err := os.WriteFile("../../shared/job", []byte(data), 0600); err != nil {
			panic(err)
		}
		return
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	http.HandleFunc("/internal/tls-ask", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("domain") == "verna-itest.example.com" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	})

	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		fmt.Fprintln(w, "ok")
	})

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		fmt.Fprintln(w, "hello from test app")
	})

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
		<-sig
		os.Exit(0)
	}()

	fmt.Printf("listening on 127.0.0.1:%s\n", port)
	if err := http.ListenAndServe("127.0.0.1:"+port, nil); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}
