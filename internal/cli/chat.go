package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/patrikcze/llmtui/internal/app"
	"github.com/patrikcze/llmtui/internal/history"
	"github.com/patrikcze/llmtui/internal/provider"
	"github.com/patrikcze/llmtui/internal/tui"
)

func newChatCmd(r *Root) *cobra.Command {
	flags := chatFlags{}

	cmd := &cobra.Command{
		Use:   "chat [prompt]",
		Short: "Start an interactive chat session",
		Long: "Start an interactive chat session.\n\n" +
			"An optional prompt is sent as the first message once the provider\n" +
			"answers its startup health check; if it does not, the prompt is left\n" +
			"unsent in the composer. The prompt is sent as plain text, never run as\n" +
			"a /command. Quote it so the shell does not expand it, and use -- before\n" +
			"a prompt that starts with '-'. It is recorded in your shell history.",
		Example: "  llmtui chat 'How to count to 3?'\n  llmtui chat --continue 'And to 4?'",
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r.initialPrompt = strings.TrimSpace(strings.Join(args, " "))
			return r.launchChat(r, flags.resumeName, flags.continueLatest)
		},
	}

	addChatFlags(cmd, &flags)
	return cmd
}

type chatFlags struct {
	resumeName     string
	continueLatest bool
}

func addChatFlags(cmd *cobra.Command, flags *chatFlags) {
	cmd.Flags().StringVar(&flags.resumeName, "resume", "", "resume a saved session by name (see: llmtui history)")
	cmd.Flags().BoolVarP(&flags.continueLatest, "continue", "c", false, "resume the most recently saved session")
	cmd.MarkFlagsMutuallyExclusive("resume", "continue")
}

func runChat(r *Root, resumeName string, continueLatest bool) error {
	prov, err := app.BuildActiveProvider(r.cfg)
	if err != nil {
		return fmt.Errorf("start chat: %w", err)
	}
	snapshot, err := r.activeHarness(context.Background(), prov)
	if err != nil {
		_ = provider.CloseProvider(prov)
		return fmt.Errorf("activate harness: %w", err)
	}
	cfgPath, _ := r.configPath()
	opts := tui.Options{
		Config:        r.cfg,
		Harness:       snapshot,
		Provider:      prov,
		Model:         r.cfg.ActiveModel(),
		ConfigPath:    cfgPath,
		InitialPrompt: r.initialPrompt,
	}

	if resumeName != "" || continueLatest {
		dir, err := r.historyDir()
		if err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		var name string
		var sess history.Session
		if continueLatest {
			name, sess, err = history.Latest(dir)
		} else {
			name = resumeName
			sess, err = history.Load(dir, name)
		}
		if err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		opts.ResumeSession = &sess
		opts.ResumeSessionName = name
	}

	return tui.Run(opts)
}
