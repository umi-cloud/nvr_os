package factoryctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"factory-pc/internal/proto"
)

type agingCheckpointDoc struct {
	StartedAt  string            `json:"started_at"`
	UpdatedAt  string            `json:"updated_at"`
	ElapsedS   int               `json:"elapsed_s"`
	TargetS    int               `json:"target_s"`
	MaxTempC   int               `json:"max_temp_c"`
	LimitTempC int               `json:"limit_temp_c"`
	Loads      []proto.AgingLoad `json:"loads"`
}

type shortRebootsDoc struct {
	Count      int    `json:"count"`
	InProgress bool   `json:"in_progress"`
	LastAt     string `json:"last_at"`
}

type agingWorkerSpec struct {
	Name         string
	Cmd          []string
	RoundTimeout time.Duration
	StallTimeout time.Duration
	CheckMemFail bool
}

type agingWorkerState struct {
	mu           sync.Mutex
	rounds       int
	lastProgress time.Time
	status       string // running | pass | fail
	errMsg       string
}

func (w *agingWorkerState) snapshot() (rounds int, lastProg time.Time, status, errMsg string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.rounds, w.lastProgress, w.status, w.errMsg
}

func (w *agingWorkerState) markRoundDone(at time.Time) {
	w.mu.Lock()
	w.rounds++
	w.lastProgress = at
	w.mu.Unlock()
}

func (w *agingWorkerState) markFail(msg string) {
	w.mu.Lock()
	if w.status != "fail" {
		w.status = "fail"
		w.errMsg = msg
	}
	w.mu.Unlock()
}

// AgingRunOptions 允许测试覆盖时长阈值而不修改生产默认配置。
type AgingRunOptions struct {
	TargetDuration     time.Duration
	CheckpointFirst    time.Duration
	CheckpointInterval time.Duration
	PollInterval       time.Duration
	KillGrace          time.Duration
}

// Aging 执行多路并发老化测试，严格落实：
// - 多路 worker（如 memtester 768M × 3），每路独立 round_timeout_sec & stall_timeout_sec；
// - 进程组 Setpgid + SIGTERM -> 5s -> SIGKILL；
// - 正常达标先置 stopping 标志再收载（彻底杜绝 kill_tree 误判 FAIL）；
// - 满 60s 写首检查点并每 300s 原子更新，正常 SIGTERM 删除检查点与短时重启计数；
// - <60s 异常重启连续达 max_short_reboots（默认 3）锁 AGING_FAIL；
// - 输出结构化 /userdata/.factory-ctl-aging.json 与 /userdata/.factory-ctl-aging-fail.json。
func (c *Controller) Aging(ctx context.Context, opts AgingRunOptions) error {
	if c.Cfg == nil {
		return &ExitError{Code: ExitUsage, Msg: "board config not loaded"}
	}
	if !c.isMounted(c.Paths.UserdataDir) {
		c.setLED("fail", false)
		return fmt.Errorf("%s is not mounted", c.Paths.UserdataDir)
	}

	lock, err := AcquireLock(c.Paths.AgingLockFile())
	if err != nil {
		return err
	}
	defer lock.Release()

	// 若已存在持久化老化失败记录，禁止覆盖现场，直接恢复进度并返回失败
	if raw, rerr := os.ReadFile(c.Paths.AgingFailFile()); rerr == nil && len(bytes.TrimSpace(raw)) > 0 {
		if ag, _, ok := proto.ParseAgingFailJSON(string(raw)); ok {
			_ = c.writeAgingProgress(ag)
			c.setLED("fail", false)
			return &ExitError{Code: ExitFail, Msg: "existing aging failure: " + ag.FailReason}
		}
	}

	targetDur := opts.TargetDuration
	if targetDur <= 0 {
		targetDur = time.Duration(c.Cfg.Aging.Minutes) * time.Minute
	}
	cpFirst := opts.CheckpointFirst
	if cpFirst <= 0 {
		cpFirst = time.Duration(c.Cfg.Aging.CheckpointFirstSec) * time.Second
	}
	cpInterval := opts.CheckpointInterval
	if cpInterval <= 0 {
		cpInterval = time.Duration(c.Cfg.Aging.CheckpointIntervalSec) * time.Second
	}
	pollInterval := opts.PollInterval
	if pollInterval <= 0 {
		pollInterval = c.AgingPollInterval
		if pollInterval <= 0 {
			pollInterval = 10 * time.Second
		}
	}
	killGrace := opts.KillGrace
	if killGrace <= 0 {
		killGrace = c.AgingKillGrace
		if killGrace <= 0 {
			killGrace = 5 * time.Second
		}
	}
	maxShort := c.Cfg.Aging.MaxShortReboots
	if maxShort <= 0 {
		maxShort = 3
	}

	// 1. 恢复上次异常掉电/看门狗复位残留的检查点（运行满 60s 后异常中断）
	if recovered, rerr := c.recoverInterruptedAgingCheckpoint(int(targetDur.Seconds())); rerr != nil {
		return rerr
	} else if recovered {
		c.setLED("fail", false)
		return &ExitError{Code: ExitFail, Msg: "aging interrupted unexpectedly (recovered from checkpoint)"}
	}

	// 2. 短时异常重启（<60s）计数：连续达到 max_short_reboots 直接锁 AGING_FAIL
	if locked, serr := c.checkAndTrackShortReboots(maxShort, int(targetDur.Seconds())); serr != nil {
		return serr
	} else if locked {
		c.setLED("fail", false)
		return &ExitError{Code: ExitFail, Msg: fmt.Sprintf("aging locked after %d consecutive short reboots (<%ds)", maxShort, int(cpFirst.Seconds()))}
	}

	workers := expandAgingWorkers(c.Cfg.Aging.Loads)
	if len(workers) == 0 {
		return &ExitError{Code: ExitUsage, Msg: "no aging loads configured"}
	}

	// 清理历史 PASS 产物，避免陈旧 JSON 污染本次老化
	_ = os.Remove(c.Paths.AgingResultFile())
	_ = os.Remove(c.Paths.AgingRunJSONFile())
	c.setLED("aging", false)

	startTime := time.Now()
	startedISO := c.now().UTC().Format(time.RFC3339)

	workerStates := make(map[string]*agingWorkerState, len(workers))
	for _, ws := range workers {
		workerStates[ws.Name] = &agingWorkerState{
			lastProgress: startTime,
			status:       "running",
		}
	}

	var stopping atomic.Bool
	workerCtx, cancelWorkers := context.WithCancel(context.Background())
	defer cancelWorkers()

	var wg sync.WaitGroup
	for _, ws := range workers {
		ws := ws
		st := workerStates[ws.Name]
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.runAgingWorker(workerCtx, &stopping, ws, st, killGrace)
		}()
	}

	var (
		failReason      string
		maxTemp         int
		curTemp         int
		lastCheckpoint  time.Time
		checkpointWrote bool
		interrupted     bool
	)

	buildLoads := func(finalStatus string) []proto.AgingLoad {
		loads := make([]proto.AgingLoad, 0, len(workers))
		for _, ws := range workers {
			r, _, st, em := workerStates[ws.Name].snapshot()
			if st != "fail" && finalStatus == "pass" {
				st = "pass"
			}
			loads = append(loads, proto.AgingLoad{
				Name:    ws.Name,
				Rounds:  r,
				Status:  st,
				Message: em,
			})
		}
		return loads
	}

	for {
		if ctx.Err() != nil {
			interrupted = true
			break
		}
		elapsed := time.Since(startTime)
		elSec := int(elapsed.Seconds())

		// 温控巡检
		temp, terr := c.maxTempC()
		if terr != nil {
			if failReason == "" {
				failReason = "thermal sensor unreadable"
			}
		} else {
			curTemp = temp
			if temp > maxTemp {
				maxTemp = temp
			}
			if temp >= c.Cfg.Aging.MaxTempC && failReason == "" {
				failReason = fmt.Sprintf("thermal %dC >= %dC", temp, c.Cfg.Aging.MaxTempC)
			}
		}

		// 各路负载失败与轮次停滞检测
		nowMono := time.Now()
		for _, ws := range workers {
			r, lastProg, st, em := workerStates[ws.Name].snapshot()
			if st == "fail" && failReason == "" {
				failReason = fmt.Sprintf("%s %s", ws.Name, em)
			}
			if st != "fail" && ws.StallTimeout > 0 && nowMono.Sub(lastProg) >= ws.StallTimeout {
				msg := fmt.Sprintf("stalled (no round completed in %ds, rounds=%d)", int(ws.StallTimeout.Seconds()), r)
				workerStates[ws.Name].markFail(msg)
				if failReason == "" {
					failReason = fmt.Sprintf("%s %s", ws.Name, msg)
				}
			}
		}

		loadsSnap := buildLoads("running")
		_ = c.writeAgingProgress(proto.AgingStatus{
			Status:     "running",
			ElapsedS:   elSec,
			TargetS:    int(targetDur.Seconds()),
			TempC:      curTemp,
			MaxTempC:   maxTemp,
			LimitTempC: c.Cfg.Aging.MaxTempC,
			Loads:      loadsSnap,
			FailReason: failReason,
		})

		// 满 checkpoint_first_sec (60s) 落首份检查点并清除短时重启计数，此后每 checkpoint_interval_sec (300s) 原子更新
		if failReason == "" && elapsed >= cpFirst {
			if !checkpointWrote || nowMono.Sub(lastCheckpoint) >= cpInterval {
				cpDoc := agingCheckpointDoc{
					StartedAt:  startedISO,
					UpdatedAt:  c.now().UTC().Format(time.RFC3339),
					ElapsedS:   elSec,
					TargetS:    int(targetDur.Seconds()),
					MaxTempC:   maxTemp,
					LimitTempC: c.Cfg.Aging.MaxTempC,
					Loads:      loadsSnap,
				}
				if raw, merr := json.Marshal(cpDoc); merr == nil {
					if AtomicWriteFile(c.Paths.AgingCheckpointFile(), append(raw, '\n'), 0o644) == nil {
						checkpointWrote = true
						lastCheckpoint = nowMono
						// 已存活越过 60s，后续掉电由 checkpoint 兜底，清空短时重启计数
						_ = os.Remove(c.Paths.AgingShortRebootsFile())
					}
				}
			}
		}

		if failReason != "" || elapsed >= targetDur {
			break
		}

		// 等待下一次巡检，但若剩余时长短于 pollInterval 则精确唤醒
		waitDur := pollInterval
		if rem := targetDur - elapsed; rem > 0 && rem < waitDur {
			waitDur = rem
		}
		if err := c.sleep(ctx, waitDur); err != nil {
			interrupted = true
			break
		}
	}

	// 关键顺序：先置 stopping 标志，再取消全部 worker 并回收进程组，彻底杜绝停载误判 FAIL！
	stopping.Store(true)
	cancelWorkers()
	wg.Wait()

	// 正常 SIGTERM/SIGINT 退出：清检查点与短时重启计数，绝不误锁 AGING_FAIL
	if interrupted {
		_ = os.Remove(c.Paths.AgingCheckpointFile())
		_ = os.Remove(c.Paths.AgingShortRebootsFile())
		SyncFS()
		_ = FsyncPath(c.Paths.UserdataDir)
		return &ExitError{Code: ExitSigTerm, Msg: "aging stopped gracefully by signal"}
	}

	elSec := int(time.Since(startTime).Seconds())
	targetSec := int(targetDur.Seconds())
	finISO := c.now().UTC().Format(time.RFC3339)

	// 停载后复查：所有在 stopping 前记录的失败 + 全部负载至少完成 1 轮
	if failReason == "" {
		for _, ws := range workers {
			r, _, st, em := workerStates[ws.Name].snapshot()
			if st == "fail" {
				failReason = fmt.Sprintf("%s %s", ws.Name, em)
				break
			}
			if r < 1 {
				msg := "completed 0 rounds"
				workerStates[ws.Name].markFail(msg)
				failReason = fmt.Sprintf("%s %s", ws.Name, msg)
				break
			}
		}
	}

	if failReason != "" {
		loadsSnap := buildLoads("fail")
		failDoc := proto.AgingFailDoc{
			FinishedAt: finISO,
			ElapsedS:   elSec,
			TargetS:    targetSec,
			Reason:     failReason,
			MaxTempC:   maxTemp,
			LimitTempC: c.Cfg.Aging.MaxTempC,
			Loads:      make(map[string]proto.AgingFailLoad, len(loadsSnap)),
		}
		for _, ld := range loadsSnap {
			failDoc.Loads[ld.Name] = proto.AgingFailLoad{
				Rounds: ld.Rounds,
				Status: ld.Status,
				Err:    ld.Message,
			}
		}
		agFail := proto.AgingStatus{
			Status:     "fail",
			ElapsedS:   elSec,
			TargetS:    targetSec,
			TempC:      curTemp,
			MaxTempC:   maxTemp,
			LimitTempC: c.Cfg.Aging.MaxTempC,
			Loads:      loadsSnap,
			FailReason: failReason,
			FinishedAt: finISO,
		}
		_ = c.persistAgingFail(failDoc, agFail)
		_ = os.Remove(c.Paths.AgingCheckpointFile())
		_ = os.Remove(c.Paths.AgingShortRebootsFile())
		SyncFS()
		_ = FsyncPath(c.Paths.UserdataDir)
		c.setLED("fail", false)
		return &ExitError{Code: ExitFail, Msg: fmt.Sprintf("aging FAIL after %ds: %s", elSec, failReason)}
	}

	// 全部负载达标 PASS
	loadsSnap := buildLoads("pass")
	agPass := proto.AgingStatus{
		Status:     "pass",
		ElapsedS:   elSec,
		TargetS:    targetSec,
		TempC:      curTemp,
		MaxTempC:   maxTemp,
		LimitTempC: c.Cfg.Aging.MaxTempC,
		Loads:      loadsSnap,
		FinishedAt: finISO,
	}
	if err := c.writeAgingProgress(agPass); err != nil {
		return err
	}
	passRaw, _ := json.Marshal(agPass)
	passRaw = append(passRaw, '\n')
	_ = AtomicWriteFile(c.Paths.AgingRunJSONFile(), passRaw, 0o644)
	if err := AtomicWriteFile(c.Paths.AgingResultFile(), passRaw, 0o644); err != nil {
		return err
	}
	_ = os.Remove(c.Paths.AgingCheckpointFile())
	_ = os.Remove(c.Paths.AgingShortRebootsFile())
	SyncFS()
	_ = FsyncPath(c.Paths.UserdataDir)

	if err := c.Vendor.WriteStage(ctx, "aging-pass"); err != nil {
		c.setLED("fail", false)
		return fmt.Errorf("aging passed but failed to set stage=aging-pass: %w", err)
	}
	c.setLED("pass", false)
	return nil
}

func expandAgingWorkers(loads []AgingLoadConfig) []agingWorkerSpec {
	var out []agingWorkerSpec
	for _, ld := range loads {
		if len(ld.Cmd) == 0 || strings.TrimSpace(ld.Name) == "" {
			continue
		}
		n := ld.Workers
		if n <= 0 {
			n = 1
		}
		checkMem := strings.Contains(strings.ToLower(ld.Name), "ddr") ||
			strings.Contains(strings.ToLower(ld.Cmd[0]), "memtester")
		for i := 1; i <= n; i++ {
			name := ld.Name
			if n > 1 {
				name = fmt.Sprintf("%s%d", ld.Name, i)
			}
			out = append(out, agingWorkerSpec{
				Name:         name,
				Cmd:          append([]string(nil), ld.Cmd...),
				RoundTimeout: time.Duration(ld.RoundTimeoutSec) * time.Second,
				StallTimeout: time.Duration(ld.StallTimeoutSec) * time.Second,
				CheckMemFail: checkMem,
			})
		}
	}
	return out
}

func (c *Controller) runAgingWorker(ctx context.Context, stopping *atomic.Bool, ws agingWorkerSpec, st *agingWorkerState, killGrace time.Duration) {
	for {
		if stopping.Load() || ctx.Err() != nil {
			return
		}
		roundErr := c.runOneAgingRound(ctx, stopping, ws, killGrace)
		if stopping.Load() || ctx.Err() != nil {
			// 停载期间子进程被 SIGTERM/SIGKILL 退出，严禁记为 FAIL
			return
		}
		if roundErr != nil {
			st.markFail(roundErr.Error())
			return
		}
		st.markRoundDone(time.Now())
	}
}

func (c *Controller) runOneAgingRound(ctx context.Context, stopping *atomic.Bool, ws agingWorkerSpec, killGrace time.Duration) error {
	// 单元测试注入自定义 CmdRunner 时（非 OSRunner）走 Runner.Run
	if _, isOS := c.runner().(OSRunner); !isOS {
		roundCtx := ctx
		var cancel context.CancelFunc
		if ws.RoundTimeout > 0 {
			roundCtx, cancel = context.WithTimeout(ctx, ws.RoundTimeout)
			defer cancel()
		}
		out, serr, err := c.runner().Run(roundCtx, ws.Cmd[0], ws.Cmd[1:]...)
		if stopping.Load() || ctx.Err() != nil {
			return nil
		}
		if ws.CheckMemFail && strings.Contains(out+serr, "FAILURE") {
			return errors.New("memtester FAILURE detected")
		}
		if err != nil {
			if ws.RoundTimeout > 0 && errors.Is(roundCtx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("round timeout after %ds", int(ws.RoundTimeout.Seconds()))
			}
			return fmt.Errorf("round failed: %w", err)
		}
		return nil
	}

	cmd := exec.Command(ws.Cmd[0], ws.Cmd[1:]...)
	ConfigureProcessGroup(cmd)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		if stopping.Load() || ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("start failed: %w", err)
	}

	waitDone := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(waitDone)
	}()

	var roundTimer <-chan time.Time
	var timer *time.Timer
	if ws.RoundTimeout > 0 {
		timer = time.NewTimer(ws.RoundTimeout)
		roundTimer = timer.C
		defer timer.Stop()
	}

	select {
	case <-waitDone:
		if stopping.Load() || ctx.Err() != nil {
			return nil
		}
		if ws.CheckMemFail && (bytes.Contains(outBuf.Bytes(), []byte("FAILURE")) || bytes.Contains(errBuf.Bytes(), []byte("FAILURE"))) {
			return errors.New("memtester FAILURE detected")
		}
		if waitErr != nil {
			return fmt.Errorf("round failed: %w", waitErr)
		}
		return nil
	case <-roundTimer:
		TerminateProcessGroup(cmd.Process.Pid, killGrace, waitDone)
		if stopping.Load() || ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("round timeout after %ds", int(ws.RoundTimeout.Seconds()))
	case <-ctx.Done():
		TerminateProcessGroup(cmd.Process.Pid, killGrace, waitDone)
		return nil
	}
}

func (c *Controller) recoverInterruptedAgingCheckpoint(defaultTargetS int) (bool, error) {
	cpPath := c.Paths.AgingCheckpointFile()
	raw, err := os.ReadFile(cpPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	var cp agingCheckpointDoc
	_ = json.Unmarshal(raw, &cp)
	if cp.TargetS <= 0 {
		cp.TargetS = defaultTargetS
	}
	if cp.LimitTempC <= 0 && c.Cfg != nil {
		cp.LimitTempC = c.Cfg.Aging.MaxTempC
	}
	finTS := cp.UpdatedAt
	if finTS == "" {
		finTS = c.now().UTC().Format(time.RFC3339)
	}
	clock := fmt.Sprintf("%02d:%02d", cp.ElapsedS/60, cp.ElapsedS%60)
	reason := fmt.Sprintf("aging interrupted unexpectedly (watchdog reset or power loss, last checkpoint %s, max %dC)", clock, cp.MaxTempC)

	loadsMap := make(map[string]proto.AgingFailLoad, len(cp.Loads))
	for _, ld := range cp.Loads {
		loadsMap[ld.Name] = proto.AgingFailLoad{
			Rounds: ld.Rounds,
			Status: ld.Status,
			Err:    ld.Message,
		}
	}
	failDoc := proto.AgingFailDoc{
		FinishedAt: finTS,
		ElapsedS:   cp.ElapsedS,
		TargetS:    cp.TargetS,
		Reason:     reason,
		MaxTempC:   cp.MaxTempC,
		LimitTempC: cp.LimitTempC,
		Loads:      loadsMap,
	}
	agFail := proto.AgingStatus{
		Status:     "fail",
		ElapsedS:   cp.ElapsedS,
		TargetS:    cp.TargetS,
		MaxTempC:   cp.MaxTempC,
		LimitTempC: cp.LimitTempC,
		Loads:      cp.Loads,
		FailReason: reason,
		FinishedAt: finTS,
	}
	if err := c.persistAgingFail(failDoc, agFail); err != nil {
		return false, err
	}
	_ = os.Remove(cpPath)
	_ = os.Remove(c.Paths.AgingShortRebootsFile())
	SyncFS()
	_ = FsyncPath(c.Paths.UserdataDir)
	return true, nil
}

func (c *Controller) checkAndTrackShortReboots(maxShort, targetS int) (bool, error) {
	srPath := c.Paths.AgingShortRebootsFile()
	var doc shortRebootsDoc
	if raw, err := os.ReadFile(srPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &doc)
	}
	if doc.InProgress {
		doc.Count++
	}
	nowISO := c.now().UTC().Format(time.RFC3339)
	if doc.Count >= maxShort {
		reason := fmt.Sprintf("aging locked after %d consecutive short reboots (<%ds, check power supply)", doc.Count, c.Cfg.Aging.CheckpointFirstSec)
		failDoc := proto.AgingFailDoc{
			FinishedAt: nowISO,
			ElapsedS:   0,
			TargetS:    targetS,
			Reason:     reason,
			MaxTempC:   0,
			LimitTempC: c.Cfg.Aging.MaxTempC,
		}
		agFail := proto.AgingStatus{
			Status:     "fail",
			ElapsedS:   0,
			TargetS:    targetS,
			LimitTempC: c.Cfg.Aging.MaxTempC,
			FailReason: reason,
			FinishedAt: nowISO,
		}
		if err := c.persistAgingFail(failDoc, agFail); err != nil {
			return false, err
		}
		_ = os.Remove(srPath)
		SyncFS()
		_ = FsyncPath(c.Paths.UserdataDir)
		return true, nil
	}
	doc.InProgress = true
	doc.LastAt = nowISO
	raw, _ := json.Marshal(doc)
	if err := AtomicWriteFile(srPath, append(raw, '\n'), 0o644); err != nil {
		return false, err
	}
	_ = FsyncPath(c.Paths.UserdataDir)
	return false, nil
}

func (c *Controller) writeAgingProgress(ag proto.AgingStatus) error {
	raw, err := json.Marshal(ag)
	if err != nil {
		return err
	}
	return AtomicWriteFile(c.Paths.AgingProgressFile(), append(raw, '\n'), 0o644)
}

func (c *Controller) persistAgingFail(failDoc proto.AgingFailDoc, agStatus proto.AgingStatus) error {
	// 确定性排序 Loads
	if len(agStatus.Loads) > 1 {
		sort.Slice(agStatus.Loads, func(i, j int) bool { return agStatus.Loads[i].Name < agStatus.Loads[j].Name })
	}
	failRaw, err := json.Marshal(failDoc)
	if err != nil {
		return err
	}
	if err := AtomicWriteFile(c.Paths.AgingFailFile(), append(failRaw, '\n'), 0o644); err != nil {
		return err
	}
	agRaw, err := json.Marshal(agStatus)
	if err != nil {
		return err
	}
	agRaw = append(agRaw, '\n')
	_ = AtomicWriteFile(c.Paths.AgingProgressFile(), agRaw, 0o644)
	_ = AtomicWriteFile(c.Paths.AgingRunJSONFile(), agRaw, 0o644)
	return AtomicWriteFile(c.Paths.AgingResultFile(), agRaw, 0o644)
}
