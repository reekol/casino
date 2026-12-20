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

type catalogClient struct {
    conn *websocket.Conn
    writeMu sync.Mutex
}

type catalogHub struct {
    mu sync.Mutex
    clients map[*catalogClient]struct{}
}

func newCatalogHub() *catalogHub {
    return &catalogHub{clients: make(map[*catalogClient]struct{})}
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

    client := &catalogClient{conn: conn}
    // Keep the version snapshot and initial message ordered against concurrent broadcasts.
    s.mu.Lock()
    s.catalogHub.mu.Lock()
    if err := conn.WriteJSON(catalogEvent{Type: "catalog.ready", Version: s.catalogVersion}); err != nil {
        s.catalogHub.mu.Unlock()
        s.mu.Unlock()
        _ = conn.Close()
        return
    }
    s.catalogHub.clients[client] = struct{}{}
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
                client.writeMu.Lock()
                _ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
                err := conn.WriteMessage(websocket.PingMessage, nil)
                client.writeMu.Unlock()
                if err != nil { return }
            }
        }
    }()
    for {
        if _, _, err := conn.ReadMessage(); err != nil { break }
    }
    close(done)
    s.catalogHub.remove(client)
}

func (h *catalogHub) remove(client *catalogClient) {
    h.mu.Lock()
    delete(h.clients, client)
    h.mu.Unlock()
    _ = client.conn.Close()
}

func (h *catalogHub) broadcast(event catalogEvent) {
    payload, err := json.Marshal(event)
    if err != nil { return }
    h.mu.Lock()
    defer h.mu.Unlock()
    for client := range h.clients {
        client.writeMu.Lock()
        _ = client.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
        err := client.conn.WriteMessage(websocket.TextMessage, payload)
        client.writeMu.Unlock()
        if err != nil {
            delete(h.clients, client)
            _ = client.conn.Close()
        }
    }
}
