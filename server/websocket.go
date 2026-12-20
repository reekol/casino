package main

import (
    "encoding/json"
    "net/http"
    "strings"
    "sync"
    "time"

    "github.com/gorilla/websocket"
)

type catalogEvent struct {
    Type string `json:"type"`
    Version string `json:"version"`
}

type catalogHub struct {
    mu sync.Mutex
    clients map[*websocket.Conn]struct{}
}

func newCatalogHub() *catalogHub {
    return &catalogHub{clients: make(map[*websocket.Conn]struct{})}
}

var catalogUpgrader = websocket.Upgrader{
    ReadBufferSize: 1024,
    WriteBufferSize: 1024,
    CheckOrigin: func(r *http.Request) bool {
        origin := r.Header.Get("Origin")
        if origin == "" { return true }
        u, err := http.NewRequest(http.MethodGet, origin, nil)
        return err == nil && strings.EqualFold(u.URL.Host, r.Host)
    },
}

func (s *server) catalogWebSocket(w http.ResponseWriter, r *http.Request) {
    if r.Method != http.MethodGet {
        w.Header().Set("Allow", http.MethodGet)
        writeError(w, http.StatusMethodNotAllowed, "method not allowed")
        return
    }
    conn, err := catalogUpgrader.Upgrade(w, r, nil)
    if err != nil { return }

    // Keep the version snapshot and initial message ordered against concurrent broadcasts.
    s.mu.Lock()
    s.catalogHub.mu.Lock()
    if err := conn.WriteJSON(catalogEvent{Type: "catalog.ready", Version: s.catalogVersion}); err != nil {
        s.catalogHub.mu.Unlock()
        s.mu.Unlock()
        _ = conn.Close()
        return
    }
    s.catalogHub.clients[conn] = struct{}{}
    s.catalogHub.mu.Unlock()
    s.mu.Unlock()

    conn.SetReadLimit(512)
    _ = conn.SetReadDeadline(time.Now().Add(70 * time.Second))
    conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(70 * time.Second)) })
    done := make(chan struct{})
    go func() {
        ticker := time.NewTicker(30 * time.Second)
        defer ticker.Stop()
        for {
            select {
            case <-done: return
            case <-ticker.C:
                _ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
                if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil { return }
            }
        }
    }()
    for {
        if _, _, err := conn.ReadMessage(); err != nil { break }
    }
    close(done)
    s.catalogHub.remove(conn)
}

func (h *catalogHub) remove(conn *websocket.Conn) {
    h.mu.Lock()
    delete(h.clients, conn)
    h.mu.Unlock()
    _ = conn.Close()
}

func (h *catalogHub) broadcast(event catalogEvent) {
    payload, err := json.Marshal(event)
    if err != nil { return }
    h.mu.Lock()
    defer h.mu.Unlock()
    for conn := range h.clients {
        _ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
        if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
            delete(h.clients, conn)
            _ = conn.Close()
        }
    }
}
