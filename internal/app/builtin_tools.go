package app

import (
	"strings"

	"ageage/internal/policy"
	"ageage/internal/runtime"
	"ageage/internal/sandbox"
	"ageage/internal/tools"
)

type builtinBindings struct {
	app      *application
	snapshot *snapshot
	sandbox  sandbox.Config
	fileRead tools.FileReadOptions
	search   tools.WebSearchOptions
	known    map[string]bool
}

type builtinMember struct {
	names []string
	bind  func(builtinBindings) []policy.Tool
}

func member(name string, bind func(builtinBindings) policy.Tool) builtinMember {
	return builtinMember{[]string{name}, func(b builtinBindings) []policy.Tool {
		return []policy.Tool{bind(b)}
	}}
}

type builtinPackSpec struct {
	description string
	members     []builtinMember
}

// Each member binds either one tool or a group supplied by a shared constructor.
var builtinPackSpecs = map[string]builtinPackSpec{
	"fs": {"Read, edit, and search mounted files.", []builtinMember{
		member("file_read", func(b builtinBindings) policy.Tool { return tools.NewFileRead(b.fileRead) }),
		member("file_write", func(b builtinBindings) policy.Tool { return tools.NewFileWrite(b.snapshot.roots) }),
		member("file_edit", func(b builtinBindings) policy.Tool { return tools.NewFileEdit(b.snapshot.roots) }),
		member("file_delete", func(b builtinBindings) policy.Tool { return tools.NewFileDelete(b.snapshot.roots) }),
		member("grep", func(b builtinBindings) policy.Tool { return tools.NewGrep(b.sandbox, b.snapshot.roots) }),
		member("glob", func(b builtinBindings) policy.Tool { return tools.NewGlob(b.sandbox, b.snapshot.roots) }),
	}},
	"bash": {"Run commands in the configured sandbox.", []builtinMember{
		member("bash", func(b builtinBindings) policy.Tool { return tools.NewBash(b.sandbox, b.snapshot.roots) }),
	}},
	"web": {"Search and fetch public web pages.", []builtinMember{
		member("web_search", func(b builtinBindings) policy.Tool { return tools.NewWebSearch(b.search) }),
		member("web_fetch", func(b builtinBindings) policy.Tool {
			cfg := b.snapshot.cfg.WebFetch
			return tools.NewWebFetch(tools.WebFetchOptions{Network: tools.NewNetworkPolicy(cfg.AllowedDomains, nil),
				Store: b.app.db, Timeout: seconds(cfg.TimeoutSec), MaxBinaryBytes: cfg.MaxBytes})
		}),
	}},
	"send_file": {"Deliver files to the current destination.", []builtinMember{
		member("send_file", func(b builtinBindings) policy.Tool {
			return tools.NewSendFile(tools.SendFileOptions{Roots: b.snapshot.roots, Store: b.app.db, Send: b.app.sendFile})
		}),
	}},
	"memory": {"Manage memory and inspect conversation history.", []builtinMember{
		{[]string{"memory_read", "memory_write"}, func(b builtinBindings) []policy.Tool {
			cfg := b.snapshot.cfg.Memory
			return tools.NewMemoryTools(tools.MemoryOptions{DataDir: b.app.paths.DataDir, Store: b.app.db,
				MaxBytes: cfg.MaxBytes, ContextMaxChars: cfg.ContextMaxChars, Mutex: &b.app.memoryMu})
		}},
		member("chat_history", func(b builtinBindings) policy.Tool { return tools.NewChatHistory(b.app.db) }),
	}},
	"interact": {"Ask for input and update the current plan.", []builtinMember{
		member("ask_user", func(b builtinBindings) policy.Tool { return tools.NewAskUser(b.app.askUser) }),
		member("update_todos", func(builtinBindings) policy.Tool { return runtime.TodoTool() }),
	}},
	"cron": {"Manage scheduled jobs.", []builtinMember{
		{[]string{"cron_list", "cron_upsert", "cron_manage"}, func(b builtinBindings) []policy.Tool { return b.app.scheduler.Tools() }},
	}},
	"workflow": {"Check and run Starlark workflows.", []builtinMember{
		{[]string{"workflow_list", "workflow_check", "workflow_run"}, func(b builtinBindings) []policy.Tool {
			s := b.snapshot
			return s.workflowEng.SnapshotTools(s.workflowSources, b.known, workflowLimits(s.cfg))
		}},
	}},
	"delegate": {"Delegate a bounded task to a sub-agent.", []builtinMember{
		member("delegate", func(builtinBindings) policy.Tool { return runtime.DelegateTool() }),
	}},
	"browser": {"Use the browser to inspect and interact with public websites.", []builtinMember{
		{[]string{"browser_navigate", "browser_action", "browser_content", "browser_screenshot"}, func(b builtinBindings) []policy.Tool {
			return b.snapshot.browser.Tools()
		}},
	}},
}

func KnownTools() map[string]bool {
	names := map[string]bool{runtime.OpenPackToolName: true}
	for _, pack := range builtinPackSpecs {
		for _, member := range pack.members {
			for _, name := range member.names {
				names[name] = true
			}
		}
	}
	return names
}

func (a *application) builtinPacks(s *snapshot, secrets map[string]string) map[string]runtime.Pack {
	cfg, sb := s.cfg, sandboxConfig(s.cfg)
	converters := make(map[string]tools.ConverterCommand)
	for name, def := range cfg.Multimodal.Converters {
		extensions := def.Extensions
		if len(extensions) == 0 {
			extensions = []string{name}
		}
		for _, extension := range extensions {
			converters[strings.TrimPrefix(strings.ToLower(extension), ".")] = tools.ConverterCommand{
				Command: def.Command, Args: def.Args, Timeout: seconds(def.TimeoutSec)}
		}
	}
	converter := tools.NewConverter(tools.ConverterOptions{Commands: converters, Sandbox: sb})
	search := cfg.WebSearch
	apiKey, endpoint := secrets["web_search.api_key"], search.BaseURL
	switch search.Backend {
	case "brave":
		if secrets["web_search.brave_api_key"] != "" {
			apiKey = secrets["web_search.brave_api_key"]
		}
	case "tavily":
		if secrets["web_search.tavily_api_key"] != "" {
			apiKey = secrets["web_search.tavily_api_key"]
		}
	case "searxng":
		if search.SearXNGURL != "" {
			endpoint = search.SearXNGURL
		}
	}
	bindings := builtinBindings{
		app: a, snapshot: s, sandbox: sb, known: knownWorkflowTools(cfg),
		fileRead: tools.FileReadOptions{Roots: s.roots, Store: a.db, Converter: converter,
			Vision: cfg.Multimodal.Vision, MaxImageBytes: cfg.Multimodal.MaxAttachmentBytes},
		search: tools.WebSearchOptions{Provider: search.Backend, Endpoint: endpoint, APIKey: apiKey,
			Network:    tools.NewNetworkPolicy(search.AllowedDomains, search.BlockedDomains),
			MaxResults: search.MaxResults, Timeout: seconds(search.TimeoutSec), Logger: a.log},
	}
	packs := make(map[string]runtime.Pack, len(builtinPackSpecs))
	for name, spec := range builtinPackSpecs {
		pack := runtime.Pack{Description: spec.description}
		for _, member := range spec.members {
			pack.Tools = append(pack.Tools, member.bind(bindings)...)
		}
		packs[name] = pack
	}
	return packs
}
