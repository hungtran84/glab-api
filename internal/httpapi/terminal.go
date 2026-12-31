package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/hungtran84/glab-api/internal/k8s"
)

const (
	wsPingInterval = 25 * time.Second
	wsPongWait     = 70 * time.Second
	wsWriteWait    = 10 * time.Second
)

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

type resizeMsg struct {
	Type string `json:"type"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

type sizeQueue struct {
	ch chan remotecommand.TerminalSize
}

func newSizeQueue() *sizeQueue {
	return &sizeQueue{ch: make(chan remotecommand.TerminalSize, 8)}
}

func (q *sizeQueue) Next() *remotecommand.TerminalSize {
	sz, ok := <-q.ch
	if !ok {
		return nil
	}
	return &sz
}

func (q *sizeQueue) Push(cols, rows uint16) {
	if cols == 0 || rows == 0 {
		return
	}
	select {
	case q.ch <- remotecommand.TerminalSize{Width: cols, Height: rows}:
	default:
	}
}

func (q *sizeQueue) Close() {
	close(q.ch)
}

type wsWriter struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func (w *wsWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	if err := w.conn.WriteMessage(websocket.TextMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *wsWriter) Ping() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(wsWriteWait))
	return w.conn.WriteMessage(websocket.PingMessage, nil)
}

func handleTerminalWS(logger *slog.Logger, store k8s.SessionStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.PathValue("id")
		if sessionID == "" {
			sessionID = r.URL.Query().Get("sessionId")
		}
		if sessionID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":   "bad_request",
				"message": "session id is required",
			})
			return
		}
		if store == nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":   "unavailable",
				"message": "kubernetes session store not configured",
			})
			return
		}

		sess, err := store.Get(r.Context(), sessionID)
		if err != nil {
			if err == k8s.ErrNotFound {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
				return
			}
			logger.Error("terminal lookup failed", "sessionId", sessionID, "err", err)
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal_error", "message": "failed to attach terminal"})
			return
		}
		if !ownsSession(r, sess) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "lab session not found"})
			return
		}
		if sess.Status != "Ready" || sess.Namespace == "" {
			writeJSON(w, http.StatusConflict, map[string]string{
				"error":   "not_ready",
				"message": "lab session is not Ready yet",
			})
			return
		}

		shellPod := sess.ShellPodName
		if shellPod == "" {
			shellPod = "lab-shell"
		}
		container := "shell"
		command := []string{"/bin/sh"}
		if len(sess.Environments) > 0 {
			target := sess.Environments[0]
			if want := r.URL.Query().Get("env"); want != "" {
				for _, e := range sess.Environments {
					if e.Name == want {
						target = e
					}
				}
			}
			if target.PodName != "" {
				shellPod = target.PodName
			}
			if target.Container != "" {
				container = target.Container
			}
			if len(target.Command) > 0 {
				command = target.Command
			}
		}

		conn, err := wsUpgrader.Upgrade(w, r, nil)
		if err != nil {
			logger.Error("websocket upgrade failed", "sessionId", sessionID, "err", err)
			return
		}
		defer conn.Close()

		_ = store.TouchActivity(r.Context(), sessionID)

		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()

		_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
		conn.SetPongHandler(func(string) error {
			_ = conn.SetReadDeadline(time.Now().Add(wsPongWait))
			return nil
		})

		writer := &wsWriter{conn: conn}
		stdinReader, stdinWriter := io.Pipe()
		sq := newSizeQueue()
		sq.Push(100, 30)

		// Heartbeat ping loop to keep Cloudflare Tunnel WS alive.
		go func() {
			ticker := time.NewTicker(wsPingInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := writer.Ping(); err != nil {
						cancel()
						return
					}
				}
			}
		}()

		// Read keystrokes / resize JSON from WebSocket client.
		go func() {
			defer func() {
				_ = stdinWriter.Close()
				sq.Close()
				cancel()
			}()
			for {
				_, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if len(data) > 0 && data[0] == '{' {
					var rm resizeMsg
					if json.Unmarshal(data, &rm) == nil && rm.Type == "resize" {
						sq.Push(rm.Cols, rm.Rows)
						continue
					}
				}
				if _, err := stdinWriter.Write(data); err != nil {
					return
				}
			}
		}()

		logger.Info("attaching terminal websocket", "sessionId", sessionID, "namespace", sess.Namespace, "pod", shellPod)
		if err := store.ExecTerminal(ctx, sess.Namespace, shellPod, container, command, stdinReader, writer, sq); err != nil {
			logger.Info("terminal exec ended", "sessionId", sessionID, "err", err)
		}
	}
}
