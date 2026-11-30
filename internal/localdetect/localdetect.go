// Package localdetect finds model servers already running on this computer (Ollama, LM Studio, llama.cpp's
// llama-server, vLLM, Jan) on their default ports of 127.0.0.1, with short timeouts, and lists their models,
// so System > Models and the setup wizard can offer them as aliases. Nothing is added without a click.
package localdetect

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Kind is one server type and where it listens by default.
type Kind struct {
	ID, Name string
	Base     string // http://127.0.0.1:PORT
}

// Kinds are the servers looked for.
var Kinds = []Kind{
	{"ollama", "Ollama", "http://127.0.0.1:11434"},
	{"lmstudio", "LM Studio", "http://127.0.0.1:1234"},
	{"llamacpp", "llama.cpp server", "http://127.0.0.1:8080"},
	{"vllm", "vLLM", "http://127.0.0.1:8000"},
	{"jan", "Jan", "http://127.0.0.1:1337"},
}

// Model is one model a server offers.
type Model struct {
	ID    string `json:"id"`
	Tools bool   `json:"tools"` // the server says it does tool calls with it (tool mode native; else json)
}

// Server is a server that answered.
type Server struct {
	Kind   string  `json:"kind"`
	Name   string  `json:"name"`
	APIBase string `json:"api_base"` // OpenAI-compatible base for an alias (…/v1)
	Models []Model `json:"models"`
	Note   string  `json:"note,omitempty"`
}

// AliasModel is the model string for an alias on this server ("openai/<id>": every one of these speaks the
// OpenAI API at APIBase).
func (s Server) AliasModel(m Model) string { return "openai/" + m.ID }

// ToolMode is the alias's tool mode for m.
func ToolMode(m Model) string {
	if m.Tools {
		return "native"
	}
	return "json"
}

// Timeout is per request.
var Timeout = 700 * time.Millisecond

// Detect probes every kind in parallel (bases: Kinds' unless overridden by id, for tests).
func Detect(ctx context.Context, bases map[string]string) []Server {
	var (
		mu  sync.Mutex
		out []Server
		wg  sync.WaitGroup
	)
	c := &http.Client{Timeout: Timeout}
	for _, k := range Kinds {
		k := k
		if b, ok := bases[k.ID]; ok {
			k.Base = b
		} else if b := envBase(k.ID); b != "" {
			k.Base = b
		}
		if k.Base == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, ok := probe(ctx, c, k); ok {
				mu.Lock()
				out = append(out, s)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool { return order(out[i].Kind) < order(out[j].Kind) })
	return out
}

// envBase is a server's address from its own setting: Ollama's OLLAMA_HOST ("0.0.0.0:11500", "http://127.0.0.1:11500"),
// or DIXIE_<KIND>_URL (DIXIE_LMSTUDIO_URL=http://127.0.0.1:1235) for a server moved off its default port.
func envBase(id string) string {
	v := strings.TrimSpace(os.Getenv("DIXIE_" + strings.ToUpper(id) + "_URL"))
	if v == "" && id == "ollama" {
		v = strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	}
	if v == "" {
		return ""
	}
	if !strings.Contains(v, "://") {
		v = "http://" + v
	}
	u, err := url.Parse(v)
	if err != nil || u.Host == "" {
		return ""
	}
	host, port := u.Hostname(), u.Port()
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	if port == "" {
		return ""
	}
	return u.Scheme + "://" + net.JoinHostPort(host, port)
}

func order(id string) int {
	for i, k := range Kinds {
		if k.ID == id {
			return i
		}
	}
	return len(Kinds)
}

func getJSON(ctx context.Context, c *http.Client, u string, v any) bool {
	return doJSON(ctx, c, http.MethodGet, u, nil, v)
}

func doJSON(ctx context.Context, c *http.Client, method, u string, body io.Reader, v any) bool {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return false
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v) == nil
}

type oaiModels struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

func probe(ctx context.Context, c *http.Client, k Kind) (Server, bool) {
	s := Server{Kind: k.ID, Name: k.Name, APIBase: k.Base + "/v1"}
	switch k.ID {
	case "ollama":
		var tags struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if !getJSON(ctx, c, k.Base+"/api/tags", &tags) {
			return s, false
		}
		for _, m := range tags.Models {
			var show struct {
				Capabilities []string `json:"capabilities"`
			}
			doJSON(ctx, c, http.MethodPost, k.Base+"/api/show", strings.NewReader(`{"model":`+jsonStr(m.Name)+`}`), &show)
			s.Models = append(s.Models, Model{ID: m.Name, Tools: has(show.Capabilities, "tools")})
		}
		return s, true
	case "lmstudio":
		var v0 struct {
			Data []struct {
				ID           string   `json:"id"`
				Type         string   `json:"type"`
				Capabilities []string `json:"capabilities"`
			} `json:"data"`
		}
		if getJSON(ctx, c, k.Base+"/api/v0/models", &v0) {
			for _, m := range v0.Data {
				if m.Type == "embeddings" {
					continue
				}
				s.Models = append(s.Models, Model{ID: m.ID, Tools: has(m.Capabilities, "tool_use")})
			}
			return s, true
		}
	case "llamacpp":
		var ms oaiModels
		if !getJSON(ctx, c, k.Base+"/v1/models", &ms) {
			return s, false
		}
		var props struct {
			ChatTemplate string `json:"chat_template"`
		}
		getJSON(ctx, c, k.Base+"/props", &props)
		tools := strings.Contains(props.ChatTemplate, "tools")
		for _, m := range ms.Data {
			s.Models = append(s.Models, Model{ID: m.ID, Tools: tools})
		}
		if props.ChatTemplate != "" && !tools {
			s.Note = "its chat template has no tool calls: tools go through constrained JSON"
		}
		return s, true
	}
	// LM Studio without its v0 API, vLLM, Jan: the OpenAI list; tool calls need server-side flags we cannot see
	var ms oaiModels
	if !getJSON(ctx, c, k.Base+"/v1/models", &ms) {
		return s, false
	}
	for _, m := range ms.Data {
		s.Models = append(s.Models, Model{ID: m.ID})
	}
	if k.ID == "vllm" {
		s.Note = "tool mode json: vLLM calls tools natively only when started with --enable-auto-tool-choice"
	}
	return s, true
}

func has(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }
