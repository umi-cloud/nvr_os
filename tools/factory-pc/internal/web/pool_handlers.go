package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"factory-pc/internal/ledger"
	"factory-pc/internal/pool"
	"factory-pc/internal/workflow"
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

// handlePoolReconcile 一键核销补账：将板端已确认 pcba-pass && cert_verified 但号池仍停留在 reserved 的记录先写台账再置为 used。
func (s *Server) handlePoolReconcile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.Pool == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "号池功能未初始化"})
		return
	}
	var body struct {
		SN string `json:"sn"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	targetSN := strings.ToUpper(strings.TrimSpace(body.SN))

	op, ok := s.beginGlobalAction()
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前有写号/签发/出货或核销任务正在执行，请稍后再试", "code": "busy"})
		return
	}
	defer s.endAction()

	s.mu.RLock()
	boardList := make([]workflow.BoardSnapshot, 0, len(s.boards))
	for _, b := range s.boards {
		boardList = append(boardList, b)
	}
	s.mu.RUnlock()

	pending := s.detectPendingReconcile(boardList)
	var targets []ReconcileItem
	for _, item := range pending {
		if targetSN == "" || item.SN == targetSN {
			targets = append(targets, item)
		}
	}
	if len(targets) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "当前无可核销的待核对主板"})
		return
	}
	lw := s.ledgerWriter()
	if err := lw.CheckWritable(); err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}

	reconciled := make([]string, 0, len(targets))
	for _, item := range targets {
		// 先落盘台账再核销号池：若台账写入失败则号池仍维持 reserved，保留待核对告警以便重试
		if _, err := lw.Append(ledger.Record{
			Station:     "pcba",
			Board:       item.Board,
			OSFamily:    item.OSFamily,
			DeviceSN:    item.SN,
			MAC1:        item.MAC1,
			MAC2:        item.MAC2,
			StageBefore: "pcba",
			StageAfter:  "pcba-pass",
			PCBASummary: "reconciled",
			Result:      "PASS",
			Operator:    op,
		}); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "补记台账失败: " + err.Error()})
			return
		}
		if err := s.Pool.MarkUsed(item.SN, "", item.Board, op); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "号池核销失败（台账已补记）: " + err.Error()})
			return
		}
		reconciled = append(reconciled, item.SN)
	}
	s.setOutcome("已完成号池核销与台账补记："+strings.Join(reconciled, ", "), "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reconciled": reconciled})
}
