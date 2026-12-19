package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"ageage/internal/policy"
	"ageage/internal/store"
)

type OpenPackFunc func(context.Context, string) (string, error)
type AvailablePacksFunc func(context.Context) []string

func NewOpenPack(available AvailablePacksFunc, open OpenPackFunc) policy.Tool {
	type args struct{ Name string }
	return tool[args]{readMeta("open_pack"), "Open an available tool pack, skill, or workflow by name.",
		object(schema{"name": described("Name of the pack, skill, or workflow.", nonempty())}, "name"),
		func(ctx context.Context, args args) (policy.ToolResult, error) {
			if open == nil || available == nil {
				return policy.ToolResult{}, fail(policy.PermissionDenied, "Pack loading is unavailable.")
			}
			names := available(ctx)
			if slices.Contains(names, args.Name) {
				text, err := open(ctx, args.Name)
				if err == nil || (!errors.Is(err, store.ErrNotFound) && !errors.Is(err, os.ErrNotExist)) {
					return policy.ToolResult{Text: text}, err
				}
			}
			return policy.ToolResult{}, &policy.ErrorEnvelope{
				Category: policy.NotFound, Message: fmt.Sprintf("Pack %q is unavailable.", args.Name),
				Hint: packSuggestions(args.Name, names),
			}
		}}
}

func packSuggestions(name string, names []string) string {
	type candidate struct {
		name     string
		distance int
	}
	input := []rune(strings.ToLower(name))
	matches := make([]candidate, 0, len(names))
	for _, option := range names {
		if name != option {
			matches = append(matches, candidate{option, editDistance(input, []rune(strings.ToLower(option)))})
		}
	}
	slices.SortFunc(matches, func(a, b candidate) int {
		if a.distance == b.distance {
			return strings.Compare(a.name, b.name)
		}
		return a.distance - b.distance
	})
	var suggestions []string
	for _, match := range matches[:min(3, len(matches))] {
		suggestions = append(suggestions, match.name)
	}
	if len(suggestions) == 0 {
		return ""
	}
	return "Closest available names: " + strings.Join(suggestions, ", ")
}

func editDistance(a, b []rune) int {
	distances := make([]int, len(b)+1)
	for j := range distances {
		distances[j] = j
	}
	for i, left := range a {
		diagonal := distances[0]
		distances[0] = i + 1
		for j, right := range b {
			cost := 0
			if left != right {
				cost = 1
			}
			previous := distances[j+1]
			distances[j+1] = min(distances[j]+1, previous+1, diagonal+cost)
			diagonal = previous
		}
	}
	return distances[len(b)]
}
