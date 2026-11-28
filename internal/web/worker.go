package web

// A small client for the Python worker (dixie/worker_api.py): JSON POSTs carrying X-Dixie-Worker-Token when
// DIXIE_WORKER_TOKEN is set. The reader uses it for what needs PyMuPDF or the saved family model: rendering a
// PDF page into the page cache (/render), quote boxes on a PDF's text layer (/boxes) and a report's nearest
// neighbours in its family (/family-neighbours).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// workerError is a worker answer other than 200: its status and {"error"} text (or the body).
type workerError struct {
	Status int
	Msg    string
}

func (e *workerError) Error() string { return fmt.Sprintf("worker %d: %s", e.Status, e.Msg) }

var workerClient = &http.Client{}

// workerPost sends body as JSON to the worker and decodes a 200 answer into out (raw bytes when out is
// *[]byte). Non-200 answers come back as *workerError.
func (s *Server) workerPost(ctx context.Context, path string, body, out any, timeout time.Duration) error {
	if s.Worker == "" {
		return errors.New("no worker configured")
	}
	js, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.Worker, "/")+path, bytes.NewReader(js))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := os.Getenv("DIXIE_WORKER_TOKEN"); tok != "" {
		req.Header.Set("X-Dixie-Worker-Token", tok)
	}
	resp, err := workerClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		msg := strings.TrimSpace(string(b))
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		return &workerError{resp.StatusCode, msg}
	}
	if raw, ok := out.(*[]byte); ok {
		*raw = b
		return nil
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
