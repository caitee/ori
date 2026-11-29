package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
	"time"

	appcore "ori/internal/app"
	"ori/internal/bus"
	"ori/internal/config"
	"ori/internal/llm"
	"ori/internal/process"
	"ori/internal/tool/shell"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/cancelreader"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var agentCmd = &cobra.Command{
	Use:   "agent",
	Short: "Interact with the agent",
	RunE:  runAgent,
}

var (
	agentMessageFlag   string
	agentSessionFlag   string
	agentWorkspaceFlag string
	agentConfigFlag    string
	agentMarkdownFlag  bool
	agentLogsFlag      bool
)

func init() {
	agentCmd.Flags().StringVarP(&agentMessageFlag, "message", "m", "", "Message to send to the agent")
	agentCmd.Flags().StringVarP(&agentSessionFlag, "session", "s", "", "Session ID (default: generate unique session per run)")
	agentCmd.Flags().StringVarP(&agentWorkspaceFlag, "workspace", "w", "", "Workspace directory")
	agentCmd.Flags().StringVarP(&agentConfigFlag, "config", "c", "", "Config file path")
	agentCmd.Flags().BoolVarP(&agentMarkdownFlag, "markdown", "", true, "Render assistant output as Markdown")
	agentCmd.Flags().BoolVarP(&agentLogsFlag, "logs", "", false, "Show ori runtime logs during chat")
}

// generateSessionKey creates a unique session key for this invocation.
func generateSessionKey() string {
	return fmt.Sprintf("cli:session-%d", time.Now().UnixNano())
}

// resolveSessionKey returns the session key to use: if the user provided
// an explicit -s value, use it; otherwise generate a fresh session.
func resolveSessionKey(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	return generateSessionKey()
}

func runAgent(cmd *cobra.Command, args []string) error {
	// Replaying -m after re-exec would submit the same command indefinitely.
	if name, _, _ := strings.Cut(agentMessageFlag, " "); name == "/restart" {
		fmt.Fprintln(cmd.OutOrStdout(), "This single-message session exits after the command. Run ori agent to start an interactive session.")
		return nil
	}
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	cfg, err := config.Load(agentConfigFlag)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	if agentWorkspaceFlag != "" {
		cfg.Agents.Workspace = agentWorkspaceFlag
	}

	app, err := appcore.New(cfg)
	if err != nil {
		return fmt.Errorf("create app: %w", err)
	}
	if err := app.Start(ctx); err != nil {
		return fmt.Errorf("start app: %w", err)
	}

	sessionKey := resolveSessionKey(agentSessionFlag)
	chatID := sessionKey
	if idx := strings.Index(sessionKey, ":"); idx != -1 {
		chatID = sessionKey[idx+1:]
	}

	if agentMessageFlag != "" {
		err := runAgentSingle(ctx, app, sessionKey, chatID)
		return errors.Join(err, app.Stop()) // A one-shot invocation must never replay its input.
	}
	runAgentInteractive(ctx, app, cfg, sessionKey, chatID)
	if err := app.Stop(); err != nil {
		return err
	}
	select {
	case <-app.Dispatcher.RestartRequested():
		return process.Restart()
	default:
		return nil
	}
}

// runAgentSingle sends one prompt through the dispatcher, waits for the
// outbound response, and prints it to stdout.
func runAgentSingle(ctx context.Context, app *appcore.App, sessionKey, chatID string) error {
	outbound := app.Bus.ConsumeOutbound()
	input := approvalInput{file: os.Stdin}
	defer input.close()
	interactive := term.IsTerminal(int(os.Stdin.Fd()))

	if err := app.Bus.SendInbound(ctx, bus.InboundMessage{
		Channel:    "cli",
		SenderID:   "user",
		ChatID:     chatID,
		Content:    agentMessageFlag,
		SessionKey: sessionKey,
	}); err != nil {
		return fmt.Errorf("submit prompt: %w", err)
	}

	for {
		select {
		case msg, ok := <-outbound:
			if !ok {
				return errors.New("response queue closed before the prompt finished")
			}
			if msg.SessionKey != "" && msg.SessionKey != sessionKey || msg.ChatID != chatID {
				continue
			}
			if prompt, ok := msg.Metadata[bus.OutboundMetadataApproval].(appcore.ApprovalPrompt); ok {
				decision, err := input.ask(ctx, app.Dispatcher.RestartRequested(), prompt, os.Stderr, interactive)
				if err != nil {
					return err
				}
				resolveApproval(app.Approvals, prompt, decision, os.Stderr)
				continue
			}
			var terminalErr error
			reason, _ := msg.Metadata["stop_reason"].(string)
			if reason == string(llm.StopReasonError) || reason == string(llm.StopReasonAborted) {
				terminalErr = fmt.Errorf("prompt ended with stop reason %s", reason)
			}
			if msg.Metadata[bus.OutboundMetadataAgentEventFinal] == true && msg.Reasoning == "" && msg.Content == "" {
				return terminalErr
			}
			fmt.Println()
			fmt.Println(assistantLabelStyle.Render("ori:"))
			fmt.Println()
			if msg.Reasoning != "" {
				fmt.Println(renderReasoningMarkdown(msg.Reasoning))
			}
			fmt.Print(renderMarkdown(msg.Content))
			if msg.Metadata[bus.OutboundMetadataToolMessage] != true {
				return terminalErr
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-app.Dispatcher.RestartRequested():
			return errors.New("restart interrupted the prompt")
		}
	}

}

// Keep buffered, typed-ahead answers across successful prompts. After an
// interruption a fresh reader prevents a late decision resolving the old request.
type approvalInput struct {
	file   *os.File
	reader cancelreader.CancelReader
	lines  *bufio.Reader
}

func (in *approvalInput) close() {
	if in.reader != nil {
		in.reader.Close()
		in.reader = nil
		in.lines = nil
	}
}

func (in *approvalInput) ask(ctx context.Context, restart <-chan struct{}, prompt appcore.ApprovalPrompt, out io.Writer, interactive bool) (shell.ApprovalDecision, error) {
	if !interactive {
		return askApproval(prompt, nil, out, false), nil
	}
	if in.reader == nil {
		r, err := cancelreader.NewReader(in.file)
		if err != nil {
			return shell.ApprovalDenied, err
		}
		in.reader = r
		in.lines = bufio.NewReader(r)
	}
	answers := make(chan shell.ApprovalDecision, 1)
	go func(lines *bufio.Reader) { answers <- askApproval(prompt, lines, out, true) }(in.lines)
	var err error
	select {
	case answer := <-answers:
		return answer, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-restart:
		err = errors.New("restart interrupted the prompt")
	case <-prompt.Done:
	}
	if in.reader.Cancel() {
		<-answers
		in.close()
	} else {
		// Some console drivers cannot interrupt a read already in progress.
		// Release its handles when it returns; never let it resolve this prompt.
		r := in.reader
		in.reader = nil
		in.lines = nil
		go func() { <-answers; r.Close() }()
		if err == nil {
			err = errors.New("approval expired while the terminal was waiting for input")
		}
	}
	return shell.ApprovalDenied, err
}

func resolveApproval(approvals *appcore.CommandApprovals, prompt appcore.ApprovalPrompt, decision shell.ApprovalDecision, out io.Writer) {
	if !approvals.Resolve(prompt.ID, decision) && decision != shell.ApprovalDenied {
		fmt.Fprintln(out, "The approval request already expired, so the command did not run.")
	}
}

// askApproval shows prompt on out and reads the answer from in. It denies
// when in is not an interactive terminal.
func askApproval(prompt appcore.ApprovalPrompt, in *bufio.Reader, out io.Writer, interactive bool) shell.ApprovalDecision {
	fmt.Fprintf(out, "\nAllow this command?\n  %s\n  Why: %s\n", strings.ReplaceAll(prompt.Command, "\n", "\n  "), strings.Join(prompt.Reasons, "; "))
	if !interactive {
		fmt.Fprintln(out, "Denied: stdin is not a terminal.")
		return shell.ApprovalDenied
	}
	choices := "[y] allow once"
	if len(prompt.Rules) > 0 {
		choices += fmt.Sprintf(", [a] allow %s for this session", strings.Join(prompt.Rules, ", "))
	}
	fmt.Fprintf(out, "%s, [n] deny: ", choices)
	line, _ := in.ReadString('\n')
	switch strings.TrimSpace(strings.ToLower(line)) {
	case "y", "yes":
		return shell.ApprovalOnce
	case "a":
		if len(prompt.Rules) > 0 {
			return shell.ApprovalForSession
		}
	}
	return shell.ApprovalDenied
}

func runAgentInteractive(ctx context.Context, app *appcore.App, cfg *config.Config, sessionKey, chatID string) {
	restoreLogs := configureInteractiveLogging(agentLogsFlag)
	defer restoreLogs()

	model := newInteractiveModel(app.Dispatcher, app.Bus, sessionKey, chatID, renderBanner(cfg, sessionKey))
	model.setCLIRoute = app.SetCLIRoute
	app.SetCLIRoute(sessionKey, chatID)
	p := tea.NewProgram(model, interactiveProgramOptions()...)
	defer model.shutdown()
	model.SetProgram(p)
	if _, err := p.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "interactive mode error:", err)
	}
}

func configureInteractiveLogging(showLogs bool) func() {
	writer := interactiveLogWriter(showLogs)
	previousSlog := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writer, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	})))
	log.SetOutput(writer)
	return func() {
		slog.SetDefault(previousSlog)
		log.SetOutput(os.Stderr)
	}
}

func interactiveLogWriter(showLogs bool) io.Writer {
	if showLogs {
		return os.Stderr
	}
	return io.Discard
}

func interactiveProgramOptions() []tea.ProgramOption {
	return []tea.ProgramOption{
		tea.WithoutSignals(),
	}
}

// renderBanner composes the startup banner: the ASCII star straddles the
// panel's top-right corner (two rows above the top border, the middle row
// sitting in a gap cut out of the border, two rows landing in the panel's
// first content rows). The panel has a fixed width so it doesn't sprawl on
// wide terminals, with a small margin between the star and the border so
// neither crowds the other.
func renderBanner(cfg *config.Config, sessionKey string) string {
	_ = sessionKey // session is intentionally omitted from the banner

	const (
		desiredW  = 68
		starW     = 7
		starGap   = 2 // blank cells between star and border
		starShift = 6 // shift star from right edge by this many cells
	)

	panelW := desiredW
	if tw := getTerminalWidth(); tw > 0 && tw < panelW {
		panelW = tw
	}
	if panelW < 40 {
		panelW = 40
	}

	fg := func(code, s string) string {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(code)).Render(s)
	}
	fgBold := func(code, s string) string {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(code)).Bold(true).Render(s)
	}
	fgItalic := func(code, s string) string {
		return lipgloss.NewStyle().Foreground(lipgloss.Color(code)).Italic(true).Render(s)
	}

	const (
		borderC  = "240"
		starC    = "86"
		titleC   = "86"
		labelC   = "245"
		valueC   = "252"
		taglineC = "245"
		sepC     = "240"
		modeC    = "245"
	)

	provider := firstNonEmpty(cfg.Agents.Provider, "-")
	model := firstNonEmpty(cfg.Agents.Model, "-")
	workspace := firstNonEmpty(shortenHome(cfg.Agents.Workspace), "-")

	title := fgBold(titleC, "ori") + "  " + fgItalic(taglineC, "a small craft in your orbit.")
	info := fg(labelC, "provider ") + fgBold(valueC, provider) +
		fg(sepC, "  ·  ") +
		fg(labelC, "model ") + fgBold(valueC, model)
	ws := fg(labelC, "workspace ") + fgBold(valueC, workspace)
	contents := []string{title, "", info, ws}

	starRows := []string{
		"   .   ",
		" ./|\\, ",
		"<-=O=->",
		" '\\|/" + "`" + " ",
		"   '   ",
	}

	// starCol is the 1-based column of the star's first cell within the panel.
	// Reserve gapRight blanks plus 1 cell for the right border to its right.
	starCol := panelW - starShift - starW - 1
	if starCol < 1 {
		starCol = 1
	}

	var lines []string

	for _, row := range starRows[:2] {
		lines = append(lines, strings.Repeat(" ", starCol)+fg(starC, row))
	}

	leftDashes := starCol - starGap - 1
	if leftDashes < 0 {
		leftDashes = 0
	}
	rightDashes := panelW - starCol - starW - starGap - 1
	if rightDashes < 0 {
		rightDashes = 0
	}
	topBorder := fg(borderC, "╭"+strings.Repeat("─", leftDashes)) +
		strings.Repeat(" ", starGap) +
		fg(starC, starRows[2]) +
		strings.Repeat(" ", starGap) +
		fg(borderC, strings.Repeat("─", rightDashes)) +
		fg(borderC, "╮")
	lines = append(lines, topBorder)

	innerW := panelW - 2
	leftPad := "  "
	for i, c := range contents {
		body := leftPad + c
		bodyW := lipgloss.Width(body)
		var innerLine string
		if i < 2 {
			// Star's lower half sits in the right portion of these rows.
			targetCol := starCol - 1 // inner region starts at col 1, so subtract the left border
			padBefore := targetCol - bodyW
			if padBefore < 0 {
				padBefore = 0
			}
			afterEnd := targetCol + starW
			afterPad := innerW - afterEnd
			if afterPad < 0 {
				afterPad = 0
			}
			innerLine = body + strings.Repeat(" ", padBefore) +
				fg(starC, starRows[3+i]) +
				strings.Repeat(" ", afterPad)
		} else {
			pad := innerW - bodyW - len(leftPad)
			if pad < 0 {
				pad = 0
			}
			innerLine = body + strings.Repeat(" ", pad) + leftPad
		}
		lines = append(lines, fg(borderC, "│")+innerLine+fg(borderC, "│"))
	}

	lines = append(lines, fg(borderC, "╰"+strings.Repeat("─", panelW-2)+"╯"))

	return strings.Join(lines, "\n") + "\n\n" + indentContent(fg(modeC, "Interactive mode"), panelW) + "\n\n"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func shortenHome(p string) string {
	if p == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+string(os.PathSeparator)) {
		return "~" + p[len(home):]
	}
	return p
}
