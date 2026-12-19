package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"euler/internal/agent"
	"euler/internal/auth"
	"euler/internal/bgjob"
	"euler/internal/chatgpt"
	"euler/internal/config"
	"euler/internal/headless"
	"euler/internal/llm"
	"euler/internal/session"
	"euler/internal/settings"
	"euler/internal/skills"
	"euler/internal/termui"
	"euler/internal/theme"
	"euler/internal/tui"
)

type cliOptions struct {
	model     string
	effort    string
	prompt    string
	promptSet bool
	sessionID string
}

func parseCLI(args []string, stderr io.Writer) (cliOptions, error) {
	var opts cliOptions
	fs := flag.NewFlagSet("euler", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.model, "model", "", "Model ID (e.g. deepseek-flash or deepseek/deepseek-flash)")
	fs.StringVar(&opts.model, "m", "", "Alias for --model")
	fs.StringVar(&opts.effort, "effort", "", "Thinking effort (off, low, medium, high, xhigh, max)")
	fs.StringVar(&opts.effort, "e", "", "Alias for --effort")
	fs.StringVar(&opts.prompt, "prompt", "", "Run in headless mode with the given prompt (use '-' for stdin)")
	fs.StringVar(&opts.prompt, "p", "", "Alias for --prompt")
	fs.StringVar(&opts.sessionID, "session", "", "Resume an existing session by ID or unique prefix")
	fs.StringVar(&opts.sessionID, "s", "", "Alias for --session")

	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: euler [flags]")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Interactive TUI:")
		fmt.Fprintln(stderr, "  euler")
		fmt.Fprintln(stderr, "  euler --model deepseek/deepseek-v4-pro")
		fmt.Fprintln(stderr, "  euler -s <session-id>")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Headless mode:")
		fmt.Fprintln(stderr, "  euler -p \"summarize this repo\"")
		fmt.Fprintln(stderr, "  euler --model deepseek/deepseek-flash -p \"check git status\"")
		fmt.Fprintln(stderr, "  euler -s <session-id> -p \"follow-up question\"")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "p" || f.Name == "prompt" {
			opts.promptSet = true
		}
	})

	return opts, nil
}

func main() {
	opts, err := parseCLI(os.Args[1:], os.Stderr)
	if err != nil {
		if err == flag.ErrHelp {
			os.Exit(0)
		}
		os.Exit(2)
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "euler: %v\n", err)
		os.Exit(1)
	}

	authStore, err := auth.NewStore(cfg.AuthPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "euler: auth store init error: %v\n", err)
		os.Exit(1)
	}
	apiKey, _ := authStore.ResolveAPIKey(auth.ProviderDeepSeek, "DEEPSEEK_API_KEY")
	if apiKey == "" {
		apiKey = cfg.APIKey
	}
	opencodeKey, _ := authStore.ResolveAPIKey(auth.ProviderOpenCodeGo, "OPENCODE_API_KEY")
	if opencodeKey == "" {
		opencodeKey = cfg.OpenCodeAPIKey
	}

	store, err := session.NewStore(cfg.SessionsDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "euler: session store init error: %v\n", err)
		os.Exit(1)
	}

	settingsStore, err := settings.NewStore(cfg.SettingsPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "euler: settings store init error: %v\n", err)
		os.Exit(1)
	}
	userSettings, err := settingsStore.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "euler: load settings warning: %v (using defaults)\n", err)
		userSettings = settings.Default()
	}

	modelOverride := llm.NormalizeModelID(opts.model)
	effortOverride := strings.TrimSpace(opts.effort)

	activeModel := llm.NormalizeModelID(cfg.Model)
	switch {
	case modelOverride != "":
		activeModel = modelOverride
	case cfg.ModelFromEnv:
		activeModel = llm.NormalizeModelID(cfg.Model)
	case strings.TrimSpace(userSettings.DefaultModel) != "":
		activeModel = llm.NormalizeModelID(userSettings.DefaultModel)
	case apiKey == "" && opencodeKey != "":
		activeModel = "opencode-go/deepseek-v4.1-flash"
	}
	activeEffort := llm.NormalizeEffort(cfg.ThinkingEffort)
	if effortOverride != "" {
		activeEffort = llm.NormalizeEffort(effortOverride)
	}

	wd, _ := os.Getwd()
	discoveredSkills := skills.DiscoverAll(wd, cfg.SkillsDir, userSettings.ImportSkills)
	systemPrompt := cfg.SystemPrompt + skills.FormatForSystemPrompt(discoveredSkills)

	client := llm.NewClient(cfg.BaseURL, apiKey, activeModel, activeEffort)
	client.RegisterProvider(llm.ProviderConfig{
		ID:             llm.ProviderOpenCodeGo,
		Name:           "OpenCode Go",
		BaseURL:        cfg.OpenCodeGoBaseURL,
		APIKey:         opencodeKey,
		ExtraHeaders:   map[string]string{"x-opencode-client": "euler"},
		RequireSession: true,
	})

	chatgptProfile, chatgptErr := chatgpt.Open("default")
	if chatgptErr != nil {
		fmt.Fprintf(os.Stderr, "euler: chatgpt profile warning: %v\n", chatgptErr)
	} else {
		client.RegisterProvider(llm.ProviderConfig{
			ID:           llm.ProviderChatGPT,
			Name:         "ChatGPT (Plus / Pro)",
			BaseURL:      chatgpt.ResourceBaseURL,
			DefaultAPI:   llm.APIOpenAIResponses,
			DisableStore: true,
			HasAuth:      chatgptProfile.IsLoggedIn,
			TokenSource:  chatgptProfile.AccessToken,
			ListModelsFunc: func(ctx context.Context) ([]llm.ModelInfo, error) {
				rawModels, err := chatgptProfile.Models(ctx)
				if err != nil {
					return nil, err
				}
				out := make([]llm.ModelInfo, 0, len(rawModels))
				for _, m := range rawModels {
					name := m.Name
					if name == "" {
						name = m.Slug
					}
					levels := make([]string, 0, len(m.SupportedReasoningLevels))
					for _, rl := range m.SupportedReasoningLevels {
						if lvl := strings.TrimSpace(rl.Effort); lvl != "" {
							levels = append(levels, lvl)
						}
					}
					if len(levels) == 0 {
						levels = []string{"low", "medium", "high", "xhigh", "max"}
					}
					defLvl := strings.TrimSpace(m.DefaultReasoningLevel)
					if defLvl == "" {
						defLvl = "high"
					}
					out = append(out, llm.ModelInfo{
						ID:            llm.FormatModelRef(llm.ProviderChatGPT, m.Slug),
						Provider:      llm.ProviderChatGPT,
						API:           llm.APIOpenAIResponses,
						BaseURL:       chatgpt.ResourceBaseURL,
						Name:          name + " (ChatGPT)",
						ContextWindow: int(m.Context),
						Effort: &llm.ModelEffortCfg{
							SupportedLevels: levels,
							DefaultLevel:    defLvl,
						},
					})
				}
				return out, nil
			},
		})
	}
	ag := agent.New(client, systemPrompt)
	ag.SetCompactPrompt(cfg.CompactPrompt)
	ag.SetEnhancedPrompt(cfg.EnhancedPrompt)
	ag.SetAutoCompact(userSettings.AutoCompact, userSettings.AutoCompactTokens)
	bgMgr := bgjob.NewManager("")
	defer bgMgr.Close()
	ag.SetBackgroundManager(bgMgr)

	if opts.promptSet {
		hasKey := ag.HasAPIKey()
		if strings.TrimSpace(opts.sessionID) != "" {
			hasKey = ag.HasAnyAPIKey()
		}
		if !hasKey {
			prov, _ := llm.SplitModelRef(activeModel)
			fmt.Fprintf(os.Stderr, "euler: no %s API key configured (run `./euler` and use /login %s, or export DEEPSEEK_API_KEY / OPENCODE_API_KEY)\n", prov, prov)
			os.Exit(1)
		}
		prompt := opts.prompt
		if prompt == "-" {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				fmt.Fprintf(os.Stderr, "euler: read stdin prompt: %v\n", err)
				os.Exit(1)
			}
			prompt = string(data)
		}

		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()

		_, err := headless.Run(ctx, ag, store, headless.Options{
			Prompt:         prompt,
			SessionID:      opts.sessionID,
			ModelOverride:  modelOverride,
			EffortOverride: effortOverride,
			WorkDir:        wd,
			Stdout:         os.Stdout,
			Stderr:         os.Stderr,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "euler: %v\n", err)
			os.Exit(1)
		}
		return
	}

	themesDir, err := theme.DefaultDir()
	if err == nil {
		_ = theme.EnsureBuiltinFiles(themesDir)
	}

	app := tui.New(ag, store, activeModel, activeEffort)
	app.SetThemesDir(themesDir)
	app.SetSettingsStore(settingsStore, userSettings)
	app.SetAuthStore(authStore)
	if chatgptProfile != nil {
		app.SetChatGPTProfile(chatgptProfile)
	}
	app.SetSkillsConfig(cfg.SystemPrompt, cfg.SkillsDir, discoveredSkills)
	if strings.TrimSpace(opts.sessionID) != "" {
		sess, err := store.Load(strings.TrimSpace(opts.sessionID))
		if err != nil {
			fmt.Fprintf(os.Stderr, "euler: resume session: %v\n", err)
			os.Exit(1)
		}
		app.SetInitialSession(sess, modelOverride, effortOverride)
	}

	if err := termui.Run(app); err != nil {
		fmt.Fprintf(os.Stderr, "euler: TUI error: %v\n", err)
		os.Exit(1)
	}
}
