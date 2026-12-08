// Package voicetools binds an agentbridge.Agent to the voice agent's tool
// surface with the "Call GPT" semantics (owner decision 2026-08-10,
// AI-VOICE-SPEECHKIT-TARGET.md External Coding Agent Bridge):
//
//   - The bridge is NEVER a standing default. No agent process exists until
//     the user explicitly places the call ("Call GPT") mid-conversation.
//   - Task tools (gpt_task/gpt_status/gpt_steer/gpt_stop) work only during
//     an active call and fail closed with a speakable hint otherwise.
//   - hang_up_gpt — or the idle timeout — tears the agent process down
//     again. Threads stay resumable across calls.
//   - Approval decisions are deliberately NOT a tool: the model can announce
//     a pending approval, but only the host UI answers it
//     (Coordinator.RespondApproval, wired to the overlay card in the
//     device adapter).
//   - The model alone can never start agent work: call_gpt and every
//     gpt_task/gpt_steer block on Notifier.ConfirmAction, a host-side
//     confirmation the model cannot answer; no answer within
//     Policy.ConfirmTimeout means deny.
//   - Agent output (item summaries, agent messages, agent errors) is
//     handed to the host as Narration.AgentOutput — untrusted data the host
//     must frame as such, never as a trusted host prompt.
//
// Stability: Experimental — may change in any release.
package voicetools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/agentkit"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/internal/logutil"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/voiceagent/live"
	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/agentbridge"
)

// agentOutputSource names the coding agent when its text is framed as
// untrusted tool output for the model.
const agentOutputSource = "the coding agent (GPT/Codex)"

// Tool names the model sees. call_gpt is the only entry point; everything
// else requires the active call.
const (
	ToolCallGPT   = "call_gpt"
	ToolHangUpGPT = "hang_up_gpt"
	ToolGPTTask   = "gpt_task"
	ToolGPTStatus = "gpt_status"
	ToolGPTSteer  = "gpt_steer"
	ToolGPTStop   = "gpt_stop"
)

// Notifier is the host sink for narration, approval announcements and
// action confirmations. The device adapter delivers Narrate to the voice
// session only while it is listening; AnnounceApproval renders the overlay
// card.
type Notifier interface {
	Narrate(Narration)
	AnnounceApproval(agentbridge.ApprovalRequest)
	// WithdrawApproval removes an announced approval that can no longer be
	// answered (the call ended, the turn finished); the agent has already
	// treated it as denied.
	WithdrawApproval(id string)
	// ConfirmAction asks the USER (an on-screen card, never the model or a
	// spoken answer) whether the model-requested action may run. It blocks
	// until the user decides or ctx ends; anything but an explicit approval
	// must return false.
	ConfirmAction(ctx context.Context, action Action) bool
}

// Narration is one progress line for the voice session. Text is authored by
// this package (trusted, e.g. "GPT is done"); AgentOutput is text that came
// from the coding agent — derived from repository content the agent read —
// and must be passed to the model as clearly delimited untrusted data.
type Narration struct {
	Text        string
	AgentOutput string
}

// String renders the line for display surfaces (transcript, logs).
func (n Narration) String() string {
	if n.AgentOutput == "" {
		return n.Text
	}
	return n.Text + ": " + n.AgentOutput
}

// Action describes a model-requested action awaiting user confirmation.
// Every field is shown to the user verbatim.
type Action struct {
	Tool    string // ToolCallGPT | ToolGPTTask | ToolGPTSteer
	Project string // project alias (gpt_task)
	Path    string // project directory (gpt_task)
	Sandbox agentbridge.SandboxMode
	Text    string // the prompt (gpt_task) or instruction (gpt_steer)
}

// Project is one allowlisted working directory (mirrors the
// [agent_bridge.codex.projects] config entries).
type Project struct {
	Alias   string
	Path    string
	Sandbox agentbridge.SandboxMode
}

// Policy is the fail-closed gate for the tool surface.
type Policy struct {
	// Enabled mirrors the double config gate; false hides nothing but makes
	// call_gpt refuse with a speakable reason (the tool list is static per
	// session on most realtime providers).
	Enabled bool
	// Projects is the allowlist; gpt_task resolves aliases against it and
	// refuses anything else.
	Projects []Project
	// DefaultSandbox caps every turn; effective = min(default, project).
	DefaultSandbox agentbridge.SandboxMode
	// CallIdleHangup ends the call after inactivity (default 10 minutes).
	CallIdleHangup time.Duration
	// NarrationMinInterval rate-limits progress narration (default 20s).
	// Terminal events (done, error, approval) always narrate.
	NarrationMinInterval time.Duration
	// ConfirmTimeout bounds how long call_gpt, gpt_task and gpt_steer wait
	// for the user's on-screen confirmation before denying (default 2m).
	ConfirmTimeout time.Duration
}

func (p *Policy) normalize() {
	if p.DefaultSandbox == "" {
		p.DefaultSandbox = agentbridge.SandboxReadOnly
	}
	if p.CallIdleHangup <= 0 {
		p.CallIdleHangup = 10 * time.Minute
	}
	if p.NarrationMinInterval <= 0 {
		p.NarrationMinInterval = 20 * time.Second
	}
	if p.ConfirmTimeout <= 0 {
		p.ConfirmTimeout = 2 * time.Minute
	}
}

// Coordinator owns the call lifecycle: one optional agent process, its event
// pump, the idle timer, and the state gpt_status reports.
type Coordinator struct {
	policy   Policy
	newAgent func() agentbridge.Agent
	notifier Notifier
	logger   *slog.Logger

	mu           sync.Mutex
	agent        agentbridge.Agent
	pumpDone     chan struct{}
	busy         bool
	phase        string
	lastThread   agentbridge.ThreadRef
	recent       []string
	pendingAppr  *agentbridge.ApprovalRequest // the one approval the user may be deciding on
	taskProject  string                       // project alias of the running task
	taskSandbox  agentbridge.SandboxMode      // effective sandbox of the running task
	lastNarrated time.Time
	idleTimer    *time.Timer
}

// errDeclined is the speakable refusal when the user did not confirm.
var errDeclined = errors.New("the user did not confirm this on screen, so it was not done — ask the user to approve the card if they want it")

// confirm blocks on the host-side confirmation, bounded by ConfirmTimeout.
func (c *Coordinator) confirm(ctx context.Context, action Action) error {
	ctx, cancel := context.WithTimeout(ctx, c.policy.ConfirmTimeout)
	defer cancel()
	if !c.notifier.ConfirmAction(ctx, action) {
		c.logger.Info("voicetools: action not confirmed by the user", "tool", action.Tool, "project", action.Project)
		return errDeclined
	}
	return nil
}

// New wires a Coordinator. newAgent is invoked once per call (and the agent
// closed on hang-up), so no process outlives a call.
func New(policy Policy, newAgent func() agentbridge.Agent, notifier Notifier, logger *slog.Logger) *Coordinator {
	policy.normalize()
	if logger == nil {
		logger = logutil.Resolve(nil)
	}
	return &Coordinator{policy: policy, newAgent: newAgent, notifier: notifier, logger: logger, phase: "no_call"}
}

// CallActive reports whether a call is currently open.
func (c *Coordinator) CallActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.agent != nil
}

// RespondApproval answers a pending approval from the HOST UI (overlay
// card). Deliberately not exposed as a model tool.
func (c *Coordinator) RespondApproval(ctx context.Context, id string, d agentbridge.Decision) error {
	c.mu.Lock()
	agent := c.agent
	if c.pendingAppr != nil && c.pendingAppr.ID == id {
		c.pendingAppr = nil
	}
	c.mu.Unlock()
	if agent == nil {
		return fmt.Errorf("no active call")
	}
	return agent.RespondApproval(ctx, id, d)
}

// Close hangs up if needed. Safe to call repeatedly.
func (c *Coordinator) Close() { c.hangUp("session closed") }

// Tools returns the six-call tool surface for agentkit registration.
func (c *Coordinator) Tools() []agentkit.Tool {
	return []agentkit.Tool{
		&agentkit.FuncTool{
			ToolName: ToolCallGPT,
			ToolDescription: "Place the call to GPT/Codex, the external coding agent. Use ONLY when the user " +
				"explicitly asks to call GPT (\"call GPT\", \"ruf ChatGPT an\"). The user must confirm on screen first. Reports connection, plan, and available projects.",
			Fn: c.callGPT,
		},
		&agentkit.FuncTool{
			ToolName:        ToolHangUpGPT,
			ToolDescription: "End the GPT call. Interrupts any running task; the conversation thread stays resumable for a later call.",
			Fn:              c.hangUpTool,
		},
		&agentkit.FuncTool{
			ToolName:        ToolGPTTask,
			ToolDescription: "During an active GPT call: hand a coding task to the agent in one of the allowlisted projects. The user must confirm the task on screen first. Returns once started; progress is narrated.",
			ToolSchema: agentkit.Schema{
				"type": "object",
				"properties": map[string]any{
					"project":         map[string]any{"type": "string", "description": "Allowlisted project alias"},
					"prompt":          map[string]any{"type": "string", "description": "The task for the coding agent"},
					"continue_thread": map[string]any{"type": "boolean", "description": "Continue the previous conversation thread instead of starting fresh"},
				},
				"required": []string{"project", "prompt"},
			},
			Fn: c.task,
		},
		&agentkit.FuncTool{
			ToolName:        ToolGPTStatus,
			ToolDescription: "During an active GPT call: report what the coding agent is doing right now.",
			Fn:              c.status,
		},
		&agentkit.FuncTool{
			ToolName:        ToolGPTSteer,
			ToolDescription: "During an active GPT call: inject guidance into the running task without stopping it. The user must confirm it on screen first.",
			ToolSchema: agentkit.Schema{
				"type":       "object",
				"properties": map[string]any{"instruction": map[string]any{"type": "string"}},
				"required":   []string{"instruction"},
			},
			Fn: c.steer,
		},
		&agentkit.FuncTool{
			ToolName:        ToolGPTStop,
			ToolDescription: "During an active GPT call: stop the running task (the call stays open).",
			Fn:              c.stop,
		},
	}
}

func (c *Coordinator) callGPT(ctx context.Context, _ map[string]any) (map[string]any, error) {
	if !c.policy.Enabled {
		return nil, fmt.Errorf("the coding bridge is disabled in Settings — enable agent_bridge to use Call GPT")
	}
	c.mu.Lock()
	if c.agent != nil {
		c.mu.Unlock()
		return map[string]any{"status": "already_connected", "hint": "the GPT call is already active"}, nil
	}
	c.mu.Unlock()

	if err := c.confirm(ctx, Action{Tool: ToolCallGPT}); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.agent != nil {
		c.mu.Unlock()
		return map[string]any{"status": "already_connected", "hint": "the GPT call is already active"}, nil
	}
	c.mu.Unlock()

	agent := c.newAgent()
	st := agent.Status(ctx)
	if st.Mode == agentbridge.ModeUnavailable {
		_ = agent.Close()
		detail := st.Detail
		if detail == "" {
			detail = "the coding agent is unavailable"
		}
		return map[string]any{"status": "unavailable", "detail": detail}, nil
	}

	pump := make(chan struct{})
	c.mu.Lock()
	c.agent = agent
	c.pumpDone = pump
	c.busy = false
	c.phase = "connected"
	c.pendingAppr = nil
	c.taskProject, c.taskSandbox = "", ""
	c.recent = nil
	c.mu.Unlock()
	go c.pump(agent, pump) //nolint:contextcheck // detached cleanup: hangUp must run to completion on its own timeout, not the caller ctx
	c.armIdleTimer()       //nolint:contextcheck // detached cleanup: hangUp must run to completion on its own timeout, not the caller ctx
	c.logger.Info("voicetools: gpt call opened", "auth", string(st.Auth), "plan", st.Plan, "mode", string(st.Mode))

	aliases := make([]string, 0, len(c.policy.Projects))
	for _, p := range c.policy.Projects {
		aliases = append(aliases, p.Alias)
	}
	return map[string]any{
		"status":   "connected",
		"agent":    "codex",
		"auth":     string(st.Auth),
		"plan":     st.Plan,
		"mode":     string(st.Mode),
		"projects": aliases,
	}, nil
}

func (c *Coordinator) hangUpTool(context.Context, map[string]any) (map[string]any, error) {
	c.mu.Lock()
	active := c.agent != nil
	thread := c.lastThread.ThreadID
	c.mu.Unlock()
	if !active {
		return map[string]any{"status": "no_call"}, nil
	}
	c.hangUp("hang up requested") //nolint:contextcheck // detached cleanup: hangUp must run to completion on its own timeout, not the caller ctx
	return map[string]any{"status": "ended", "thread_id": thread, "hint": "call again to resume the thread"}, nil
}

func (c *Coordinator) task(ctx context.Context, args map[string]any) (map[string]any, error) {
	agent, err := c.requireCall()
	if err != nil {
		return nil, err
	}
	alias, _ := args["project"].(string)
	prompt, _ := args["prompt"].(string)
	cont, _ := args["continue_thread"].(bool)
	if strings.TrimSpace(prompt) == "" {
		return nil, fmt.Errorf("the task prompt is empty")
	}
	project, ok := c.projectByAlias(alias)
	if !ok {
		return nil, fmt.Errorf("project %q is not allowlisted — available: %s", alias, strings.Join(c.projectAliases(), ", "))
	}
	req := agentbridge.TurnRequest{
		Project: agentbridge.Project{Alias: project.Alias, Path: project.Path, Sandbox: project.Sandbox},
		Prompt:  prompt,
		Sandbox: minSandbox(c.policy.DefaultSandbox, project.Sandbox),
	}
	c.mu.Lock()
	busy := c.busy
	c.mu.Unlock()
	if busy {
		return nil, errAgentBusy
	}
	if err := c.confirm(ctx, Action{Tool: ToolGPTTask, Project: project.Alias, Path: project.Path, Sandbox: req.Sandbox, Text: prompt}); err != nil {
		return nil, err
	}
	// The call may have ended (or been replaced) while the user decided, and
	// the turn is reserved, with its project and sandbox, before it starts:
	// an approval the agent raises at once already carries them, and a
	// second task confirmed meanwhile is refused instead of overwriting them.
	c.mu.Lock()
	if c.agent != agent {
		c.mu.Unlock()
		return nil, fmt.Errorf("the GPT call ended before the task was confirmed — say \"Call GPT\" again")
	}
	if c.busy {
		c.mu.Unlock()
		return nil, errAgentBusy
	}
	if cont {
		req.ThreadID = c.lastThread.ThreadID
	}
	prevPhase, prevProject, prevSandbox := c.phase, c.taskProject, c.taskSandbox
	c.busy = true
	c.phase = "working"
	c.taskProject = project.Alias
	c.taskSandbox = req.Sandbox
	c.mu.Unlock()
	ref, err := agent.StartTurn(ctx, req)
	if err != nil {
		// Release the reservation, unless the call ended or was replaced
		// meanwhile (hang-up already reset the state).
		c.mu.Lock()
		if c.agent == agent {
			c.busy = false
			c.phase, c.taskProject, c.taskSandbox = prevPhase, prevProject, prevSandbox
		}
		c.mu.Unlock()
		if errors.Is(err, agentbridge.ErrBusy) {
			return nil, errAgentBusy
		}
		return nil, err
	}
	// busy and phase are not set again here: a turn that already finished
	// was reported by observe, which owns them from now on.
	c.mu.Lock()
	if ref.ThreadID != "" && c.agent == agent {
		c.lastThread = ref
	}
	c.mu.Unlock()
	c.armIdleTimer() //nolint:contextcheck // detached cleanup: hangUp must run to completion on its own timeout, not the caller ctx
	return map[string]any{"status": "started", "project": project.Alias, "sandbox": string(req.Sandbox), "thread_id": ref.ThreadID}, nil
}

var errAgentBusy = errors.New("the coding agent is already working — steer it, stop it, or ask for status")

func (c *Coordinator) status(context.Context, map[string]any) (map[string]any, error) {
	if _, err := c.requireCall(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]any{
		"phase":     c.phase,
		"busy":      c.busy,
		"thread_id": c.lastThread.ThreadID,
	}
	// Item summaries and the approval reason are the coding agent's own
	// text (shaped by repository content), so they reach the model only
	// inside the untrusted-output frame.
	if len(c.recent) > 0 {
		out["recent"] = live.FrameUntrustedToolOutput(agentOutputSource, "Recent coding agent activity", strings.Join(c.recent, "\n"))
	}
	if c.pendingAppr != nil {
		out["pending_approval"] = live.FrameUntrustedToolOutput(agentOutputSource,
			"A "+c.pendingAppr.Kind+" approval card is waiting on screen; only the user can answer it there, not by voice. The agent's stated reason follows",
			c.pendingAppr.Summary)
	}
	return out, nil
}

func (c *Coordinator) steer(ctx context.Context, args map[string]any) (map[string]any, error) {
	agent, err := c.requireCall()
	if err != nil {
		return nil, err
	}
	instruction, _ := args["instruction"].(string)
	if strings.TrimSpace(instruction) == "" {
		return nil, fmt.Errorf("the steering instruction is empty")
	}
	if err := c.confirm(ctx, Action{Tool: ToolGPTSteer, Text: instruction}); err != nil {
		return nil, err
	}
	if current, err := c.requireCall(); err != nil || current != agent {
		return nil, fmt.Errorf("the GPT call ended before the instruction was confirmed")
	}
	c.mu.Lock()
	ref := c.lastThread
	c.mu.Unlock()
	if err := agent.Steer(ctx, ref, instruction); err != nil {
		if errors.Is(err, agentbridge.ErrUnsupported) {
			return nil, fmt.Errorf("steering is not available in the current mode — stop the task and start a new one instead")
		}
		return nil, err
	}
	c.armIdleTimer() //nolint:contextcheck // detached cleanup: hangUp must run to completion on its own timeout, not the caller ctx
	return map[string]any{"status": "steered"}, nil
}

func (c *Coordinator) stop(ctx context.Context, _ map[string]any) (map[string]any, error) {
	agent, err := c.requireCall()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	ref := c.lastThread
	c.mu.Unlock()
	if err := agent.Interrupt(ctx, ref); err != nil {
		return nil, err
	}
	c.armIdleTimer() //nolint:contextcheck // detached cleanup: hangUp must run to completion on its own timeout, not the caller ctx
	return map[string]any{"status": "stopping"}, nil
}

func (c *Coordinator) requireCall() (agentbridge.Agent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agent == nil {
		return nil, fmt.Errorf("no active GPT call — say \"Call GPT\" first")
	}
	return c.agent, nil
}

func (c *Coordinator) projectByAlias(alias string) (Project, bool) {
	alias = strings.TrimSpace(alias)
	for _, p := range c.policy.Projects {
		if strings.EqualFold(p.Alias, alias) {
			if p.Sandbox == "" {
				p.Sandbox = agentbridge.SandboxReadOnly
			}
			return p, true
		}
	}
	return Project{}, false
}

func (c *Coordinator) projectAliases() []string {
	out := make([]string, 0, len(c.policy.Projects))
	for _, p := range c.policy.Projects {
		out = append(out, p.Alias)
	}
	return out
}

// hangUp tears the call down: interrupt best-effort, close the agent
// process (which denies its open approvals), stop the pump, withdraw the
// approval card, reset state.
func (c *Coordinator) hangUp(reason string) {
	c.mu.Lock()
	agent := c.agent
	pump := c.pumpDone
	timer := c.idleTimer
	c.agent = nil
	c.pumpDone = nil
	c.idleTimer = nil
	c.busy = false
	c.phase = "no_call"
	// observe never records an approval for an agent that is no longer
	// the call's, so this is the last one this agent can have open.
	pending := c.pendingAppr
	c.pendingAppr = nil
	c.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	if agent == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = agent.Interrupt(ctx, agentbridge.ThreadRef{})
	cancel()
	_ = agent.Close()
	if pump != nil {
		<-pump
	}
	// Withdraw only after the pump drained: an approval observe recorded
	// just before the hang-up may still be on its way to AnnounceApproval,
	// and withdrawing first would leave that card on screen for good.
	if pending != nil {
		c.notifier.WithdrawApproval(pending.ID)
	}
	c.logger.Info("voicetools: gpt call ended", "reason", reason)
}

// denyApproval answers an approval with deny on the agent side and removes
// its card. Used for requests the user can no longer meaningfully decide.
func (c *Coordinator) denyApproval(agent agentbridge.Agent, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := agent.RespondApproval(ctx, id, agentbridge.DecisionDeny); err != nil {
		c.logger.Debug("voicetools: approval already closed", "id", id, "error", err)
	}
	c.notifier.WithdrawApproval(id)
}

// armIdleTimer (re)starts the inactivity hang-up.
func (c *Coordinator) armIdleTimer() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agent == nil {
		return
	}
	if c.idleTimer != nil {
		c.idleTimer.Stop()
	}
	c.idleTimer = time.AfterFunc(c.policy.CallIdleHangup, func() {
		if c.CallActive() {
			c.hangUp("idle timeout")
			c.notifier.Narrate(Narration{Text: "The GPT call ended after inactivity. Say \"Call GPT\" to reconnect."})
		}
	})
}

// pump drains agent events into state + narration until the agent closes.
func (c *Coordinator) pump(agent agentbridge.Agent, done chan struct{}) {
	defer close(done)
	for ev := range agent.Events() {
		c.observe(agent, ev)
	}
}

func (c *Coordinator) observe(agent agentbridge.Agent, ev agentbridge.Event) {
	c.mu.Lock()
	if ev.ThreadID != "" {
		c.lastThread = agentbridge.ThreadRef{ThreadID: ev.ThreadID, TurnID: ev.TurnID}
	}
	var narration Narration
	var stale *agentbridge.ApprovalRequest
	force := false
	switch ev.Type {
	case agentbridge.EventItemCompleted:
		if ev.Item != nil && ev.Item.Summary != "" {
			c.pushRecent(ev.Item.Kind + ": " + ev.Item.Summary)
			if ev.Item.Kind == "command_execution" || ev.Item.Kind == "file_change" {
				narration = Narration{Text: "GPT progress", AgentOutput: ev.Item.Summary}
			}
		}
	case agentbridge.EventTurnCompleted:
		c.busy = false
		c.phase = "idle"
		narration = Narration{Text: "GPT is done", AgentOutput: c.lastAgentMessage()}
		force = true
		stale, c.pendingAppr = c.pendingAppr, nil
	case agentbridge.EventError:
		c.busy = false
		c.phase = "error"
		narration = Narration{Text: "GPT ran into a problem", AgentOutput: ev.Err}
		force = true
		stale, c.pendingAppr = c.pendingAppr, nil
	case agentbridge.EventApprovalRequested:
		if ev.Approval != nil {
			appr := *ev.Approval
			current := c.agent == agent
			busy := c.pendingAppr != nil
			if !current || busy {
				// One open card at a time, and none for a call that already
				// ended: a second request while the user is still reading
				// the first is denied rather than stacked, so a flood of
				// cards cannot hide which one is being approved.
				c.mu.Unlock()
				if err := agent.RespondApproval(context.Background(), appr.ID, agentbridge.DecisionDeny); err != nil {
					c.logger.Debug("voicetools: approval already closed", "id", appr.ID, "error", err)
				}
				c.logger.Warn("voicetools: approval request denied automatically", "kind", appr.Kind, "call_active", current, "card_open", busy)
				if current {
					c.notifier.Narrate(Narration{Text: "GPT asked for a second approval while one is still open on screen; the second request was denied automatically"})
				}
				return
			}
			appr.Project, appr.Sandbox = c.taskProject, c.taskSandbox
			c.pendingAppr = &appr
			c.phase = "awaiting_approval"
			c.mu.Unlock()
			c.notifier.AnnounceApproval(appr)
			c.notifier.Narrate(Narration{Text: "GPT is asking for approval — there is an approval card on screen; only the user can answer it there", AgentOutput: appr.Summary})
			c.armIdleTimer()
			return
		}
	case agentbridge.EventBridgeState:
		// Bridge-state text is authored by the agentbridge implementation
		// (transport degradation notices), not by the agent's output.
		narration = Narration{Text: ev.Err}
		force = true
	case agentbridge.EventThreadStarted, agentbridge.EventTurnStarted, agentbridge.EventItemStarted:
		// Lifecycle bookkeeping only — the thread ref was captured above and
		// starts are not narration-worthy (completions are).
	}
	now := time.Now()
	speak := narration.Text != "" && (force || now.Sub(c.lastNarrated) >= c.policy.NarrationMinInterval)
	if speak {
		c.lastNarrated = now
	}
	c.mu.Unlock()
	if stale != nil {
		// The turn is over; an approval it left open can no longer matter.
		c.denyApproval(agent, stale.ID)
	}
	if speak {
		c.notifier.Narrate(narration)
	}
	c.armIdleTimer()
}

func (c *Coordinator) pushRecent(entry string) {
	c.recent = append(c.recent, entry)
	if len(c.recent) > 5 {
		c.recent = c.recent[len(c.recent)-5:]
	}
}

func (c *Coordinator) lastAgentMessage() string {
	for i := len(c.recent) - 1; i >= 0; i-- {
		if strings.HasPrefix(c.recent[i], "agent_message: ") {
			return strings.TrimPrefix(c.recent[i], "agent_message: ")
		}
	}
	return ""
}

func minSandbox(a, b agentbridge.SandboxMode) agentbridge.SandboxMode {
	if a == agentbridge.SandboxWorkspaceWrite && b == agentbridge.SandboxWorkspaceWrite {
		return agentbridge.SandboxWorkspaceWrite
	}
	return agentbridge.SandboxReadOnly
}
