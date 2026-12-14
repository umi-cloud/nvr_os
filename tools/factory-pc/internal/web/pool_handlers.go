package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"factory-pc/internal/pool"
)

func (s *Server) ensurePoolIdle(w http.ResponseWriter) bool {
	if s.Pool == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "号池功能未初始化"})
		return false
	}
	s.mu.RLock()
	busy := s.busy
	s.mu.RUnlock()
	if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前有写号/签发/出货任务正在执行，请稍后再操作号池"})
		return false
	}
	return true
}

func (s *Server) handlePoolImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if !s.ensurePoolIdle(w) {
		return
	}
	var body struct {
		Filename string `json:"filename"`
		CSV      string `json:"csv"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "导入请求无效或文件过大（上限 4 MB）"})
		return
	}
	res, err := s.Pool.ImportCSV(body.Filename, body.CSV)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	msg := fmt.Sprintf("已导入号池 %s：共 %d 条（待用 %d，历史台账已用 %d）", res.SourceName, res.Total, res.Pending, res.AlreadyUsed)
	s.setOutcome(msg, "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handlePoolSkip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if !s.ensurePoolIdle(w) {
		return
	}
	var body struct {
		SN     string `json:"sn"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	if err := s.Pool.Skip(body.SN, body.Reason); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, pool.ErrConflict) {
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	s.setOutcome("已跳过号池号码 "+strings.TrimSpace(body.SN)+"，自动切换至下一条", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePoolRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if !s.ensurePoolIdle(w) {
		return
	}
	var body struct {
		SN string `json:"sn"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	if err := s.Pool.Release(body.SN); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, pool.ErrConflict) {
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	s.setOutcome("已释放保留号码 "+strings.TrimSpace(body.SN)+" 为待用状态", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePoolClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if !s.ensurePoolIdle(w) {
		return
	}
	if err := s.Pool.Clear(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.setOutcome("已清空本地 SN/MAC 号池", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePoolExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
		return
	}
	if r.URL.Query().Get("template") == "1" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="factory-pool-template.csv"`)
		_, _ = w.Write([]byte(pool.TemplateCSV()))
		return
	}
	if s.Pool == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "号池功能未初始化"})
		return
	}
	filename, content, err := s.Pool.ExportCSV()
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	_, _ = w.Write([]byte(content))
}
