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
	"time"

	"euler/internal/agent"
	"euler/internal/auth"
	"euler/internal/bgjob"
	"euler/internal/chatgpt"
	"euler/internal/config"
	"euler/internal/headless"
	"euler/internal/llm"
	"euler/internal/projectctx"
	"euler/internal/session"
	"euler/internal/settings"
	"euler/internal/skills"
	"euler/internal/termui"
	"euler/internal/theme"
	"euler/internal/tui"
)

type cliOptions struct {
	model            string
	effort           string
	prompt           string
	promptSet        bool
	sessionID        string
	listModels       bool
	listModelsFilter string
	updateModels     bool
}

func parseCLI(args []string, stderr io.Writer) (cliOptions, error) {
	var opts cliOptions

	// Support subcommand: `euler update --models` (or `euler update models`).
	if len(args) > 0 && args[0] == "update" {
		ufs := flag.NewFlagSet("euler update", flag.ContinueOnError)
		ufs.SetOutput(stderr)
		ufs.BoolVar(&opts.updateModels, "models", false, "Refresh the local model catalog (~/.euler/models.json) from all authenticated providers")
		ufs.BoolVar(&opts.updateModels, "m", false, "Alias for --models")
		ufs.Usage = func() {
			fmt.Fprintln(stderr, "Usage: euler update --models")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Refreshes ~/.euler/models.json from every authenticated provider (DeepSeek, OpenCode Go, ChatGPT, and ~/.euler/providers.json).")
			fmt.Fprintln(stderr, "")
			fmt.Fprintln(stderr, "Flags:")
			ufs.PrintDefaults()
		}
		if err := ufs.Parse(args[1:]); err != nil {
			return cliOptions{}, err
		}
		for _, pos := range ufs.Args() {
			if strings.EqualFold(strings.TrimSpace(pos), "models") {
				opts.updateModels = true
			}
		}
		if !opts.updateModels {
			ufs.Usage()
			return cliOptions{}, fmt.Errorf("missing target: run `euler update --models`")
		}
		return opts, nil
	}

	fs := flag.NewFlagSet("euler", flag.ContinueOnError)
	fs.SetOutput(stderr)

	fs.StringVar(&opts.model, "model", "", "Model ID (e.g. deepseek-flash, opencode-go/claude-haiku-5-5, chatgpt/gpt-6.3-astra)")
	fs.StringVar(&opts.model, "m", "", "Alias for --model")
	fs.StringVar(&opts.effort, "effort", "", "Thinking effort (off, low, medium, high, xhigh, max)")
	fs.StringVar(&opts.effort, "e", "", "Alias for --effort")
	fs.StringVar(&opts.prompt, "prompt", "", "Run in headless mode with the given prompt (use '-' for stdin)")
	fs.StringVar(&opts.prompt, "p", "", "Alias for --prompt")
	fs.StringVar(&opts.sessionID, "session", "", "Resume an existing session by ID or unique prefix")
	fs.StringVar(&opts.sessionID, "s", "", "Alias for --session")
	fs.BoolVar(&opts.listModels, "list-models", false, "List available models from the catalog (optional search filter arg)")

	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: euler [flags] | euler update --models")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Interactive TUI:")
		fmt.Fprintln(stderr, "  euler")
		fmt.Fprintln(stderr, "  euler --model deepseek/deepseek-v4-pro")
		fmt.Fprintln(stderr, "  euler -s <session-id>")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Model catalog:")
		fmt.Fprintln(stderr, "  euler update --models")
		fmt.Fprintln(stderr, "  euler --list-models [filter]")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Headless mode:")
		fmt.Fprintln(stderr, "  euler -p \"summarize this repo\"")
		fmt.Fprintln(stderr, "  euler --model deepseek/deepseek-flash -p \"check git status\"")
		fmt.Fprintln(stderr, "  euler -s <session-id> -p \"follow-up question\"")
		fmt.Fprintln(stderr, "")
		fmt.Fprintln(stderr, "Flags:")
		fs.PrintDefaults()
	}

	// Allow `--list-models=filter` alongside `--list-models [filter]`.
	normalizedArgs := make([]string, 0, len(args))
	for _, a := range args {
		if strings.HasPrefix(a, "--list-models=") {
			opts.listModels = true
			opts.listModelsFilter = strings.TrimPrefix(a, "--list-models=")
			continue
		}
		normalizedArgs = append(normalizedArgs, a)
	}

	if err := fs.Parse(normalizedArgs); err != nil {
		return cliOptions{}, err
	}

	fs.Visit(func(f *flag.Flag) {
		if f.Name == "p" || f.Name == "prompt" {
			opts.promptSet = true
		}
	})

	if opts.listModels && opts.listModelsFilter == "" && fs.NArg() > 0 {
		opts.listModelsFilter = strings.Join(fs.Args(), " ")
	}

	return opts, nil
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "ultra" {
		os.Exit(runUltraCLI(os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}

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
	globalCtxDir := projectctx.DefaultGlobalDir()
	projectFiles := projectctx.Discover(wd, globalCtxDir)
	discoveredSkills := skills.DiscoverAll(wd, cfg.SkillsDir, userSettings.ImportSkills)
	systemPrompt := cfg.SystemPrompt +
		projectctx.FormatForSystemPrompt(projectFiles) +
		skills.FormatForSystemPrompt(discoveredSkills)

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
					supportsImages := false
					for _, mod := range m.InputModalities {
						if strings.Contains(strings.ToLower(mod), "image") {
							supportsImages = true
							break
						}
					}
					out = append(out, llm.ModelInfo{
						ID:               llm.FormatModelRef(llm.ProviderChatGPT, m.Slug),
						Provider:         llm.ProviderChatGPT,
						API:              llm.APIOpenAIResponses,
						BaseURL:          chatgpt.ResourceBaseURL,
						Name:             name + " (ChatGPT)",
						ContextWindow:    int(m.Context),
						MaxOutputTokens:  int(m.MaxOutputTokens),
						SupportsThinking: len(levels) > 0,
						SupportsImages:   supportsImages,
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
	providersPath, _ := llm.DefaultProvidersPath()
	var customReg llm.CustomProvidersRegistration
	if customCfg, provErr := llm.LoadCustomProviders(providersPath); provErr != nil {
		fmt.Fprintf(os.Stderr, "euler: providers config warning: %v\n", provErr)
	} else {
		customReg = client.RegisterCustomProviders(customCfg)
	}

	// If no explicit model was selected and the default provider isn't authenticated,
	// fall back cleanly to the first custom local model if configured.
	if modelOverride == "" && !cfg.ModelFromEnv && strings.TrimSpace(userSettings.DefaultModel) == "" && !client.HasAPIKey() && len(customReg.ExplicitModels) > 0 {
		activeModel = customReg.ExplicitModels[0].ID
		client.SetModel(activeModel)
	}

	catalogPath, _ := llm.DefaultCatalogPath()
	var cachedModels []llm.ModelInfo
	hasCachedCatalog := false
	if cat, catErr := llm.LoadCatalog(catalogPath); catErr == nil && len(cat.Models) > 0 {
		cachedModels = cat.Models
		hasCachedCatalog = true
	}
	initialModels := llm.MergeCustomModels(cachedModels, customReg, client.HasProvider)
	if len(initialModels) > 0 {
		client.LoadCatalogModels(initialModels)
	}

	if opts.updateModels {
		reqCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		models, results, err := client.ListModelsDetailed(reqCtx)
		for _, r := range results {
			if r.Err != nil {
				fmt.Fprintf(os.Stderr, "euler: %s warning: %v\n", r.ProviderID, r.Err)
			}
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "euler: update models failed: %v\n", err)
			os.Exit(1)
		}
		if err := llm.SaveCatalog(catalogPath, models); err != nil {
			fmt.Fprintf(os.Stderr, "euler: save model catalog failed: %v\n", err)
			os.Exit(1)
		}
		var breakdown []string
		for _, r := range results {
			if r.Err == nil {
				breakdown = append(breakdown, fmt.Sprintf("%s: %d", r.ProviderID, len(r.Models)))
			}
		}
		fmt.Printf("Updated model catalog (%s): %d models (%s)\n", catalogPath, len(models), strings.Join(breakdown, ", "))
		return
	}

	if opts.listModels {
		models := initialModels
		if !hasCachedCatalog {
			reqCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			live, _, err := client.ListModelsDetailed(reqCtx)
			if err == nil && len(live) > 0 {
				models = live
				_ = llm.SaveCatalog(catalogPath, live)
			} else if len(models) == 0 {
				models = llm.DefaultModels()
				if client.HasProviderAPIKey(llm.ProviderOpenCodeGo) {
					models = append(models, llm.DefaultOpenCodeGoModels()...)
				}
			}
		}
		fmt.Print(llm.FormatCatalogTable(models, opts.listModelsFilter))
		return
	}

	ag := agent.New(client, systemPrompt)
	ag.SetSystemPromptBuilder(func() string {
		freshCtx := projectctx.Discover(wd, globalCtxDir)
		freshSkills := skills.DiscoverAll(wd, cfg.SkillsDir, userSettings.ImportSkills)
		return cfg.SystemPrompt +
			projectctx.FormatForSystemPrompt(freshCtx) +
			skills.FormatForSystemPrompt(freshSkills)
	})
	for _, info := range initialModels {
		if info.ID == activeModel && info.ContextWindow > 0 {
			ag.SetContextWindow(info.ContextWindow)
			break
		}
	}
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
	app.SetCatalogPath(catalogPath)
	if len(initialModels) > 0 {
		app.SetInitialModels(initialModels)
		if !hasCachedCatalog {
			app.SetCatalogLoaded(false)
		}
	}
	if chatgptProfile != nil {
		app.SetChatGPTProfile(chatgptProfile)
	}
	app.SetProjectContext(projectFiles)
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
