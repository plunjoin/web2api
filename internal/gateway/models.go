package gateway

import (
	"net/http"
	"time"
)

// publicModel 是下游 /v1/models 的模型视图：不暴露内部引擎归属。
type publicModel struct {
	ID          string  `json:"id"`
	Object      string  `json:"object"`
	DisplayName string  `json:"display_name,omitempty"`
	Available   bool    `json:"available"`
	Kind        string  `json:"kind,omitempty"`
	Free        bool    `json:"free,omitempty"`
	Rate        float64 `json:"rate,omitempty"`
}

// handleModels 处理 GET /v1/models。
// 目录只展示当前 Key 白名单内的模型；白名单为空表示全部放行。
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	models := s.mgr.ListModels()
	data := make([]publicModel, 0, len(models))
	info, hasKey := keyInfoFrom(r)
	for _, m := range models {
		if hasKey && !info.ModelAllowed(m.ID) {
			continue
		}
		data = append(data, publicModel{
			ID:          m.ID,
			Object:      m.Object,
			DisplayName: m.DisplayName,
			Available:   m.Available,
			Kind:        m.Kind,
			Free:        m.Free,
			Rate:        m.Rate,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

// handleHealth 处理 GET /health（免鉴权探活）。
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"status":           "ok",
		"uptime":           time.Since(s.startAt).String(),
		"engine_geminiweb": s.mgr.EngineReady("geminiweb"),
		"engine_aistudio":  s.mgr.EngineReady("aistudio"),
		"gemini_api":       s.gemini.Enabled(),
	}
	// 订阅引擎就绪状态（engine_codex / engine_workbuddy / ...）
	for name, ready := range s.mgr.EngineReadyMap() {
		if name == "geminiweb" || name == "aistudio" {
			continue
		}
		out["engine_"+name] = ready
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAccounts 处理 GET /v1/accounts。
func (s *Server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"object":   "list",
		"accounts": s.mgr.Status(),
	})
}
