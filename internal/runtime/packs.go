package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"ageage/internal/config"
	"ageage/internal/policy"
	"ageage/internal/store"
)

// Pack describes a set of tools. Open can discover tools lazily, such as from MCP.
type Pack struct {
	Description string
	Tools       []policy.Tool
	Open        func(context.Context) ([]policy.Tool, error)
}

type PackCatalogOptions struct {
	Store        *store.Store
	Always       map[string]Pack
	OnDemand     map[string]Pack
	Skills       map[string]config.Skill
	Workflows    map[string]config.WorkflowMeta
	MaxOpenPacks int
}

type catalogPack struct {
	Pack
	mu      sync.Mutex
	loading chan struct{}
	tools   []policy.Tool
	loaded  bool
}

func (p *catalogPack) load(ctx context.Context) ([]policy.Tool, error) {
	for {
		p.mu.Lock()
		if p.loaded {
			tools := p.tools
			p.mu.Unlock()
			return tools, nil
		}
		if pending := p.loading; pending != nil {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-pending:
			}
			continue
		}
		p.loading = make(chan struct{})
		p.mu.Unlock()
		return p.discover(ctx)
	}
}

func (p *catalogPack) discover(ctx context.Context) (tools []policy.Tool, err error) {
	completed := false
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if completed && err == nil {
			p.tools, p.loaded = tools, true
		}
		close(p.loading)
		p.loading = nil
	}()
	tools = slices.Clone(p.Tools)
	if p.Open != nil {
		discovered, err := p.Open(ctx)
		if err != nil {
			return nil, err
		}
		tools = append(tools, discovered...)
	}
	for _, tool := range tools {
		if tool == nil || tool.Name() == "" {
			return nil, fmt.Errorf("pack contains a tool without a name")
		}
	}
	completed = true
	return tools, ctx.Err()
}

// PackCatalog owns pack definitions and serializes changes to session mounts.
type PackCatalog struct {
	store     *store.Store
	always    map[string]*catalogPack
	onDemand  map[string]*catalogPack
	skills    map[string]config.Skill
	workflows map[string]config.WorkflowMeta
	maxOpen   int
	mu        sync.Mutex
}

func NewPackCatalog(opts PackCatalogOptions) *PackCatalog {
	copyPacks := func(packs map[string]Pack) map[string]*catalogPack {
		result := make(map[string]*catalogPack, len(packs))
		for name, pack := range packs {
			pack.Tools = slices.Clone(pack.Tools)
			result[name] = &catalogPack{Pack: pack}
		}
		return result
	}
	skills := maps.Clone(opts.Skills)
	for name, skill := range skills {
		skill.Requires = slices.Clone(skill.Requires)
		skills[name] = skill
	}
	return &PackCatalog{
		store: opts.Store, always: copyPacks(opts.Always), onDemand: copyPacks(opts.OnDemand),
		skills: skills, workflows: maps.Clone(opts.Workflows), maxOpen: opts.MaxOpenPacks,
	}
}

func (c *PackCatalog) BuildPackIndex() []PackIndexEntry {
	var index []PackIndexEntry
	for _, name := range slices.Sorted(maps.Keys(c.onDemand)) {
		index = append(index, PackIndexEntry{Kind: "pack", Name: name, Description: shortDescription(c.onDemand[name].Description)})
	}
	for _, name := range slices.Sorted(maps.Keys(c.skills)) {
		index = append(index, PackIndexEntry{Kind: "skill", Name: name, Description: shortDescription(c.skills[name].Description)})
	}
	for _, name := range slices.Sorted(maps.Keys(c.workflows)) {
		index = append(index, PackIndexEntry{Kind: "workflow", Name: name, Description: shortDescription(c.workflows[name].Description)})
	}
	return index
}

func shortDescription(description string) string {
	words := strings.Fields(description)
	return strings.Join(words[:min(len(words), 15)], " ")
}

type OpenPackOutcome struct {
	Result      policy.ToolResult
	Skill       bool
	OpenedPacks []string
	UsedPacks   []string
}

// OpenPack returns extension information or mounts tools for the given session.
func (c *PackCatalog) OpenPack(ctx context.Context, sessionID, name string) (OpenPackOutcome, error) {
	name = strings.TrimSpace(name)
	if pack := c.onDemand[name]; pack != nil {
		opened, err := c.mount(ctx, sessionID, []string{name})
		return OpenPackOutcome{
			Result:      policy.ToolResult{Text: fmt.Sprintf("Opened pack %q.", name)},
			OpenedPacks: opened, UsedPacks: []string{name},
		}, err
	}
	if skill, ok := c.skills[strings.TrimPrefix(name, "skill:")]; ok {
		opened, err := c.mount(ctx, sessionID, skill.Requires)
		return OpenPackOutcome{
			Result: policy.ToolResult{Text: skill.Body}, Skill: true,
			OpenedPacks: opened, UsedPacks: sortedUniqueCopy(skill.Requires),
		}, err
	}
	if workflow, ok := c.workflows[strings.TrimPrefix(name, "workflow:")]; ok && strings.HasPrefix(name, "workflow:") {
		filename := workflow.Filename
		if filename == "" {
			filename = strings.TrimPrefix(name, "workflow:") + ".star"
		}
		text := fmt.Sprintf("Workflow %q is available at ext/workflows/%s.", name, filename)
		if description := shortDescription(workflow.Description); description != "" {
			text += " " + description
		}
		return OpenPackOutcome{Result: policy.ToolResult{Text: text}}, nil
	}
	var names []string
	for _, entry := range c.BuildPackIndex() {
		candidate := entry.Name
		if entry.Kind != "pack" {
			candidate = entry.Kind + ":" + candidate
		}
		names = append(names, candidate)
	}
	message := fmt.Sprintf("Unknown pack %q.", truncateUTF8(name, 100))
	if hint := closestPack(name, names); hint != "" {
		message += " Did you mean " + hint + "?"
	}
	return OpenPackOutcome{}, &policy.ErrorEnvelope{Category: policy.NotFound, Message: message}
}

func (c *PackCatalog) mount(ctx context.Context, sessionID string, requested []string) ([]string, error) {
	opened, err := c.sessionPacks(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	next, err := c.mergePacks(opened, requested)
	if err != nil || slices.Equal(next, opened) {
		return opened, err
	}
	if _, err := c.toolsFor(ctx, next); err != nil {
		return nil, err
	}

	// Discovery can block on an external server. Recheck the session after it
	// finishes so concurrent opens cannot lose updates or exceed the cap.
	c.mu.Lock()
	defer c.mu.Unlock()
	opened, err = c.sessionPacks(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	next, err = c.mergePacks(opened, requested)
	if err != nil || slices.Equal(next, opened) {
		return opened, err
	}
	if _, err := c.toolsFor(ctx, next); err != nil {
		return nil, err
	}
	return next, c.setOpened(ctx, sessionID, next)
}

func (c *PackCatalog) mergePacks(opened, requested []string) ([]string, error) {
	next := slices.Clone(opened)
	for _, name := range sortedUniqueCopy(requested) {
		if c.always[name] != nil || slices.Contains(next, name) {
			continue
		}
		if c.onDemand[name] == nil {
			return nil, &policy.ErrorEnvelope{Category: policy.NotFound, Message: fmt.Sprintf("Required pack %q is unavailable.", name)}
		}
		next = append(next, name)
	}
	if len(next) > c.maxOpen && len(next) > len(opened) {
		return nil, &policy.ErrorEnvelope{Category: "limit_exceeded", Message: "The session has reached its open pack limit."}
	}
	return sortedUniqueCopy(next), nil
}

func (c *PackCatalog) sessionPacks(ctx context.Context, sessionID string) ([]string, error) {
	session, found, err := c.store.FindSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, store.ErrNotFound
	}
	return c.opened(session)
}

func (c *PackCatalog) opened(session store.Session) ([]string, error) {
	var opened []string
	if session.OpenedPacksJSON != "" {
		if err := json.Unmarshal([]byte(session.OpenedPacksJSON), &opened); err != nil {
			return nil, fmt.Errorf("decode opened packs: %w", err)
		}
	}
	opened = slices.DeleteFunc(opened, func(name string) bool { return c.onDemand[name] == nil || c.always[name] != nil })
	return sortedUniqueCopy(opened), nil
}

func (c *PackCatalog) setOpened(ctx context.Context, sessionID string, opened []string) error {
	if opened == nil {
		opened = []string{}
	}
	data, err := json.Marshal(opened)
	if err != nil {
		return err
	}
	return c.store.UpdateOpenedPacks(ctx, sessionID, string(data))
}

func (c *PackCatalog) retainOpened(ctx context.Context, sessionID string, original, hot []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, err := c.sessionPacks(ctx, sessionID)
	if err != nil {
		return err
	}
	retained := slices.DeleteFunc(slices.Clone(current), func(name string) bool {
		return slices.Contains(original, name) && !slices.Contains(hot, name)
	})
	if slices.Equal(current, retained) {
		return nil
	}
	return c.setOpened(ctx, sessionID, retained)
}

type mountedTool struct {
	tool policy.Tool
	pack string
}

func (c *PackCatalog) toolsFor(ctx context.Context, opened []string) (map[string]mountedTool, error) {
	active := make(map[string]mountedTool)
	for _, packName := range append(slices.Sorted(maps.Keys(c.always)), opened...) {
		pack := c.always[packName]
		if pack == nil {
			pack = c.onDemand[packName]
		}
		tools, err := pack.load(ctx)
		if err != nil {
			return nil, fmt.Errorf("load pack %q: %w", packName, err)
		}
		for _, tool := range tools {
			name := tool.Name()
			if _, exists := active[name]; exists {
				return nil, fmt.Errorf("duplicate tool %q in mounted packs", name)
			}
			active[name] = mountedTool{tool, packName}
		}
	}
	return active, nil
}

func closestPack(input string, names []string) string {
	input = strings.ToLower(truncateUTF8(input, 100))
	best, bestScore := "", len([]rune(input))/2+2
	for _, name := range names {
		target := strings.ToLower(name)
		_, bare, qualified := strings.Cut(target, ":")
		if !qualified || strings.Contains(input, ":") {
			bare = target
		}
		score := editDistance(input, bare)
		if input != "" && strings.HasPrefix(bare, input) {
			score = min(score, 1)
		}
		if score < bestScore || (score == bestScore && best != "" && name < best) {
			best, bestScore = name, score
		}
	}
	return best
}

func editDistance(a, b string) int {
	right := []rune(b)
	row := make([]int, len(right)+1)
	for j := range row {
		row[j] = j
	}
	for i, left := range []rune(a) {
		prev := row[0]
		row[0] = i + 1
		for j, ch := range right {
			cost := 0
			if left != ch {
				cost = 1
			}
			row[j+1], prev = min(row[j]+1, row[j+1]+1, prev+cost), row[j+1]
		}
	}
	return row[len(right)]
}
