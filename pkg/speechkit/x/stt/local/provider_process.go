package local

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/netsec"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/procguard"
)

// StartServer starts the local STT server subprocess for the configured model
// (whisper-server for a ggml file, speechkit-stt-sherpa for a Parakeet model
// directory). Blocks until ready or context cancelled.
func (p *Provider) StartServer(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("local STT server process context is required")
	}
	engine := engineForModel(p.ModelPath)
	if netsec.FullLocal() && engine != engineWhisper {
		return fmt.Errorf("data_profile_full_local: local STT engine is not whisper.cpp")
	}
	if err := procguard.RequireSpeechConfinement(); err != nil {
		return err
	}
	name := engine.serverName()
	generation, startDone, err := p.beginProcessStart()
	if err != nil {
		return err
	}
	defer p.finishProcessStart(generation, startDone)

	binaryPath, err := findBinary(engine)
	if err != nil {
		return fmt.Errorf("%s binary: %w", name, err)
	}
	if err := validateModel(engine, p.ModelPath); err != nil {
		return err
	}
	if err := p.processStartCanceled(ctx, generation); err != nil {
		return err
	}

	// An ephemeral port is discoverable. whisper.cpp's API, including /load,
	// must also require an unguessable path when reached without the proxy.
	var requestPath string
	if engine == engineWhisper {
		key, err := newProxyKey()
		if err != nil {
			return err
		}
		requestPath = "/" + key
	}
	port, err := chooseServerPort(ctx, 0)
	if err != nil {
		return err
	}
	proxy, err := startAuthProxy(ctx, p.Port, port, requestPath)
	if err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	identity, err := newServerIdentity()
	if err != nil {
		proxy.close()
		return fmt.Errorf("native STT identity: %w", err)
	}

	threads := defaultWhisperThreads()
	args, workDir := serverArgs(engine, p.ModelPath, port, threads, identity, p.GPU, requestPath)

	cmd := exec.CommandContext(ctx, binaryPath, args...) // #nosec G204 -- binaryPath is resolved by findBinary from bundle/managed locations or explicit dev opt-in.
	// The child runs from its own directory unless the model argument needs
	// the model directory (see whisperModelArgument): ggml and the Windows
	// loader also search the working directory for DLLs.
	if workDir == "" {
		workDir = filepath.Dir(binaryPath)
	}
	cmd.Dir = workDir
	cmd.Env = procguard.HostSidecarEnv()
	if subprocessPriorityLowered(p.LowerSubprocessPriority) {
		procguard.ConfigureHiddenProcess(cmd, true)
	} else {
		// The engine the dictation waits on runs above normal: see
		// procguard.ConfigureHiddenProcessRaised. Idle it uses no CPU.
		procguard.ConfigureHiddenProcessRaised(cmd)
	}
	// whisper-server prints every recognised segment to stdout, so stdout is
	// left unset (the null device): transcripts must not reach a console or
	// log. Its diagnostics (model load, backend, bind errors) go to stderr;
	// speechkit-stt-sherpa logs only to stderr and never logs transcripts.
	cmd.Stderr = procguard.ForwardOutput(os.Stderr)

	// gpu_mode is the *requested* mode; whether inference actually runs on a
	// GPU depends on how the bundled whisper-server was built (a CPU-only
	// build silently ignores "auto"/"cuda" and transcription scales with
	// audio length). whisper-server's own startup banner on stderr names the
	// backend it actually initialised — check it when latency looks CPU-bound.
	// speechkit-stt-sherpa always runs on the CPU.
	p.log().Info("starting local STT server", "server", name, "binary", binaryPath, "dir", workDir, "threads", threads, "gpu_mode", p.GPU)
	if engine == engineWhisper && args[1] == p.ModelPath && !isASCII(p.ModelPath) {
		p.log().Warn("whisper-server model path contains non-ASCII characters that cannot be passed through argv safely; move the model to an ASCII-only path if startup fails", "model", p.ModelPath)
	}
	if err := procguard.Start(cmd); err != nil {
		proxy.close()
		identity.remove()
		return fmt.Errorf("start %s: %w", name, err)
	}
	// Hand the child to the OS so it cannot outlive this process when the
	// host dies without running its cleanup path (crash, taskkill, dev-loop
	// rebuild). Assignment failing does not make the child unusable.
	procguard.AdoptOrReport(cmd, func(err error) {
		p.log().Warn("local STT server not adopted into the kill-on-exit job", "server", name, "error", err, "pid", cmd.Process.Pid)
	})
	processDone := make(chan struct{})
	p.processMu.Lock()
	if p.generation != generation {
		p.processMu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		proxy.close()
		identity.remove()
		return fmt.Errorf("%s startup generation changed unexpectedly", name)
	}
	p.cmd = cmd
	p.processDone = processDone
	p.processErr = nil
	p.identity = identity
	p.proxy = proxy
	p.activeBaseURL = proxy.baseURL
	stopAfterPublish := p.stopRequested || ctx.Err() != nil
	p.processMu.Unlock()
	go p.waitForProcess(ctx, cmd, processDone, generation)
	if stopAfterPublish {
		p.stopStartedProcess(generation, cmd, processDone)
		return fmt.Errorf("%s startup was stopped", name)
	}

	// Model load (health) and the inference warmup run here, right after the
	// process starts, so the first dictation meets a warm model. Requests
	// that arrive meanwhile wait in Transcribe and report the wait to the
	// host (SetStartupWaitObserver). A failure is returned to the caller;
	// nothing here falls back to another provider.
	warmupStarted := time.Now()
	p.log().Info("local STT warmup started", "server", name, "model", p.displayModel())
	if err := p.waitForReady(ctx); err != nil {
		p.stopStartedProcess(generation, cmd, processDone)
		p.log().Warn("local STT warmup failed", "server", name, "phase", "model_load", "error", err)
		return fmt.Errorf("%s health probe never returned ready: %w", name, err)
	}
	if err := p.waitForInferenceReady(ctx); err != nil {
		p.stopStartedProcess(generation, cmd, processDone)
		p.log().Warn("local STT warmup failed", "server", name, "phase", "inference", "error", err)
		return fmt.Errorf("%s inference probe never returned ready: %w", name, err)
	}

	if err := p.markProcessReady(generation, processDone); err != nil {
		p.stopStartedProcess(generation, cmd, processDone)
		return fmt.Errorf("%s stopped before readiness: %w", name, err)
	}
	p.log().Info("local STT warmup finished", "server", name, "model", p.displayModel(), "ms", time.Since(warmupStarted).Milliseconds())
	p.log().Info("local STT server ready", "server", name, "url", p.serverURL())
	return nil
}

func (p *Provider) beginProcessStart() (uint64, chan struct{}, error) {
	done := make(chan struct{})
	p.processMu.Lock()
	defer p.processMu.Unlock()
	switch {
	case p.stopping:
		return 0, nil, fmt.Errorf("whisper-server is stopping")
	case p.starting || p.cmd != nil:
		return 0, nil, fmt.Errorf("whisper-server is already starting or running")
	}
	p.generation++
	p.starting = true
	p.stopRequested = false
	p.processDone = nil
	p.processErr = nil
	p.startDone = done
	p.ready.Store(false)
	return p.generation, done, nil
}

func (p *Provider) finishProcessStart(generation uint64, done chan struct{}) {
	p.processMu.Lock()
	if p.generation == generation {
		p.starting = false
	}
	close(done)
	p.processMu.Unlock()
}

func (p *Provider) processStartCanceled(ctx context.Context, generation uint64) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("whisper-server startup canceled: %w", err)
	}
	p.processMu.Lock()
	defer p.processMu.Unlock()
	if p.generation != generation || p.stopRequested || p.stopping {
		return fmt.Errorf("whisper-server startup was stopped")
	}
	return nil
}

func (p *Provider) markProcessReady(generation uint64, done chan struct{}) error {
	p.processMu.Lock()
	defer p.processMu.Unlock()
	if p.generation != generation || p.processDone != done {
		return fmt.Errorf("whisper-server startup generation is no longer active")
	}
	select {
	case <-done:
		if p.processErr != nil {
			return p.processErr
		}
		return fmt.Errorf("whisper-server stopped")
	default:
	}
	if p.stopRequested || p.stopping {
		return fmt.Errorf("whisper-server startup was stopped")
	}
	p.ready.Store(true)
	return nil
}

func (p *Provider) waitForProcess(ctx context.Context, cmd *exec.Cmd, done chan struct{}, generation uint64) {
	waitErr := cmd.Wait()
	p.recordProcessExit(ctx, cmd, done, generation, waitErr)
}

func (p *Provider) recordProcessExit(ctx context.Context, cmd *exec.Cmd, done chan struct{}, generation uint64, waitErr error) {
	p.processMu.Lock()
	current := p.generation == generation && p.cmd == cmd && p.processDone == done
	expected := !current || p.stopRequested || ctx.Err() != nil
	if current {
		// The identity directory belongs to the child that just exited.
		defer p.identity.remove()
		p.identity = nil
		defer p.proxy.close()
		p.proxy = nil
		p.ready.Store(false)
		p.cmd = nil
		if expected {
			p.processErr = nil
		} else if waitErr != nil {
			if cause := describeProcessExit(waitErr); cause != "" {
				p.processErr = fmt.Errorf("whisper-server exited unexpectedly (%s): %w", cause, waitErr)
			} else {
				p.processErr = fmt.Errorf("whisper-server exited unexpectedly: %w", waitErr)
			}
		} else {
			p.processErr = fmt.Errorf("whisper-server exited unexpectedly")
		}
	}
	close(done)
	p.processMu.Unlock()
}

func (p *Provider) stopStartedProcess(generation uint64, cmd *exec.Cmd, done <-chan struct{}) {
	p.processMu.Lock()
	if p.generation == generation {
		p.stopRequested = true
	}
	p.processMu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if done != nil {
		<-done
	}
}

func defaultWhisperThreads() int {
	if raw := strings.TrimSpace(os.Getenv("SPEECHKIT_WHISPER_THREADS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	n := runtime.NumCPU()
	if n < 1 {
		return 1
	}
	if n > 8 {
		return 8
	}
	return n
}

// StopServer terminates the whisper-server subprocess.
func (p *Provider) StopServer() {
	p.stopMu.Lock()
	defer p.stopMu.Unlock()
	cmd, processDone, startDone, starting := p.beginProcessStop()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if processDone != nil {
		<-processDone
	}
	if starting && startDone != nil {
		<-startDone
	}
	p.finishProcessStop()
}

func (p *Provider) beginProcessStop() (*exec.Cmd, <-chan struct{}, <-chan struct{}, bool) {
	p.processMu.Lock()
	defer p.processMu.Unlock()
	p.stopping = true
	p.stopRequested = true
	p.ready.Store(false)
	cmd := p.cmd
	processDone := p.processDone
	startDone := p.startDone
	starting := p.starting
	return cmd, processDone, startDone, starting
}

func (p *Provider) finishProcessStop() {
	p.processMu.Lock()
	p.stopping = false
	p.processMu.Unlock()
}

// Ready reports whether the child has started and answers; it turns false
// when the child exits. A caller that must not wait for a starting server
// (the wake word check) asks this instead of calling Transcribe.
func (p *Provider) Ready() bool {
	return p != nil && p.ready.Load()
}

// RuntimeDone closes whenever the owned whisper-server subprocess exits.
// RuntimeError then reports an unexpected exit and stays nil for an explicit
// StopServer call or process-context cancellation.
func (p *Provider) RuntimeDone() <-chan struct{} {
	if p == nil {
		return nil
	}
	p.processMu.Lock()
	defer p.processMu.Unlock()
	return p.processDone
}

// RuntimeError returns why the current whisper-server child exited, once
// [Provider.RuntimeDone] has closed. It is nil while the child runs, after an
// explicit [Provider.StopServer], when the process context was cancelled, or
// on a nil receiver.
func (p *Provider) RuntimeError() error {
	if p == nil {
		return nil
	}
	p.processMu.Lock()
	defer p.processMu.Unlock()
	return p.processErr
}

func (p *Provider) runtimeExitError() error {
	done := p.RuntimeDone()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		if err := p.RuntimeError(); err != nil {
			return err
		}
		return fmt.Errorf("whisper-server stopped")
	default:
		return nil
	}
}

// SetSubprocessPriorityLowered toggles the process-wide default for whether
// SpeechKit subprocesses are spawned at BELOW_NORMAL priority. No-op on
// non-Windows. The STT server itself stays at normal priority unless its
// provider sets LowerSubprocessPriority. It forwards to
// [procguard.SetSubprocessPriorityLowered].
func SetSubprocessPriorityLowered(lowered bool) {
	procguard.SetSubprocessPriorityLowered(lowered)
}

// subprocessPriorityLowered resolves the effective setting for a provider:
// lowered only when the provider asks for it (see LowerSubprocessPriority).
func subprocessPriorityLowered(override *bool) bool {
	return override != nil && *override
}
