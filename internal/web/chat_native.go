package web

import (
	"dixie/internal/agent"
	"dixie/internal/config"
)

// nativeEnv is what the Go tools (agent.AddNative, imported by cmd/dixie) get for this research area.
func (s *Server) nativeEnv(st *chatState) *agent.NativeEnv {
	env := &agent.NativeEnv{DB: s.Pool, Workspace: s.chWorkspace(), Profile: s.Profile.Name, Repo: config.FindRepo(),
		LLM: st.llmClient(s), Models: st.models(s), Worker: s.Worker, Has: s.Profile.Features.Has, Extra: map[string]any{}}
	return env
}
