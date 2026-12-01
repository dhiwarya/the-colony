package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Status is what `agent-workspace status` shows.
type Status struct {
	Version   string    `json:"version"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"startedAt"`
	DNSName   string    `json:"dnsName"`
	Port      int       `json:"port"`
	Listening []string  `json:"listening"`
	Owner     string    `json:"owner"`
	Sessions  int       `json:"sessions"`
	Problem   string    `json:"problem,omitempty"` // why the daemon isn't serving yet
	URL       string    `json:"url,omitempty"`
}

// FolderResult is the outcome of asking for one folder.
type FolderResult struct {
	Folder string `json:"folder"`
	OK     bool   `json:"ok"`
	Error  string `json:"error,omitempty"`
}

// RequestFolders opens each folder as the daemon, so macOS shows its
// privacy prompt for the daemon (design 4.1 step 5).
func RequestFolders(home string) []FolderResult {
	var out []FolderResult
	for _, name := range []string{"Documents", "Desktop", "Downloads"} {
		p := filepath.Join(home, name)
		r := FolderResult{Folder: p}
		f, err := os.Open(p)
		if err == nil {
			_, err = f.ReadDir(1)
			f.Close()
			if err == io.EOF {
				err = nil
			}
		}
		r.OK = err == nil
		if err != nil {
			r.Error = err.Error()
		}
		out = append(out, r)
	}
	return out
}

// AdminHandler serves the local admin socket: GET /status and
// POST /folders/request. The socket itself admits only this user.
func AdminHandler(status func() Status, home string) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, status()) })
	m.HandleFunc("POST /folders/request", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, RequestFolders(home)) })
	return m
}

// AdminClient talks to the admin socket at addr.
func AdminClient(dial func(addr string, d time.Duration) (net.Conn, error), addr string) *http.Client {
	return &http.Client{Timeout: 3 * time.Minute, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(addr, 2*time.Second) },
	}}
}

// GetStatus asks a running daemon for its status.
func GetStatus(c *http.Client) (Status, error) {
	var st Status
	resp, err := c.Get("http://daemon/status")
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	return st, json.NewDecoder(resp.Body).Decode(&st)
}

// AskFolders asks a running daemon to request folder access.
func AskFolders(c *http.Client) ([]FolderResult, error) {
	var out []FolderResult
	resp, err := c.Post("http://daemon/folders/request", "application/json", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return out, json.NewDecoder(resp.Body).Decode(&out)
}
