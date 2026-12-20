// Command mockllm serves a tiny OpenAI-compatible chat endpoint used by
// the harness-mock CI workflow: the point is to verify the server can
// boot with the harness configured while the LLM is fake — the
// game-master loop talks to this and the game keeps serving.
//
// The mock answers with a fixed prose no-op completion (plus
// finish_reason and usage) so the harness's persona turn succeeds and
// its interpreter fallback parses no actions — no world mutations.
//
// Endpoints:
//
//	GET  /v1/models            — a stub model list (matches harness client)
//	POST /v1/chat/completions  — a fixed "nothing to add" completion
//
// Listen address defaults to 127.0.0.1:1234 (the CI/LM-Studio contract)
// and can be overridden with -addr or HARNESS_MOCK_ADDR.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const maxRequestBytes = 1 << 20

func main() {
	defaultAddr := os.Getenv("HARNESS_MOCK_ADDR")
	if defaultAddr == "" {
		defaultAddr = "127.0.0.1:1234"
	}
	addr := flag.String("addr", defaultAddr, "listen address (default env HARNESS_MOCK_ADDR or 127.0.0.1:1234)")
	flag.Parse()

	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{{
				"id":     "mock-gm",
				"object": "model",
			}},
		})
	})

	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		var req struct {
			Model string `json:"model"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err != nil {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
				"error": map[string]string{"message": "request body too large"},
			})
			return
		}
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error": map[string]string{"message": "malformed json request"},
				})
				return
			}
		}
		model := req.Model
		if model == "" {
			model = "mock-gm"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "mock-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": "the world holds its breath",
				},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{
				"prompt_tokens":     8,
				"completion_tokens": 5,
				"total_tokens":      13,
			},
		})
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("mock LLM listening on %s", *addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
