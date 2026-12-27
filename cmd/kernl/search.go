package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/gabrielassisxyz/kernl/internal/app"
	"github.com/gabrielassisxyz/kernl/internal/planning"
)

// planArgs is the parsed surface of `kernl plan`: the topic seed, the note
// limit, and whether the caller wants the machine-readable JSON contract.
type planArgs struct {
	asJSON     bool
	forLinking bool
	limit      int
	topic      string
	// linkBudget overrides config's planning.linkBudget for this one call. nil
	// means "whatever the config resolves to", which is what every real caller
	// wants; a value is how the curve gets swept without editing the config and
	// restarting anything.
	linkBudget *int
	// excludeID is the note the seed text belongs to, so linking retrieval does
	// not offer it, or what it already links to, back to itself.
	excludeID string
}

// parsePlanArgs turns the plan verb's args into planArgs. The limit defaults
// to 8 and is only overridden by an explicit --limit; a non-positive or
// non-numeric value is refused rather than silently falling back, because a
// typo that quietly measures the wrong depth is exactly the failure the flag
// exists to prevent.
func parsePlanArgs(args []string) (planArgs, error) {
	p := planArgs{limit: 8}
	var topicWords []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--json":
			p.asJSON = true
		case arg == "--for-linking":
			p.forLinking = true
		case arg == "--limit":
			if i+1 >= len(args) {
				return p, usagef("KERNL DISPATCH FAILURE: --limit requires a value - run: kernl search --help")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil {
				return p, usagef("KERNL DISPATCH FAILURE: --limit needs a positive integer, got %q", args[i])
			}
			if n <= 0 {
				return p, usagef("KERNL DISPATCH FAILURE: --limit must be positive, got %d", n)
			}
			p.limit = n
		case arg == "--link-budget":
			if i+1 >= len(args) {
				return p, usagef("KERNL DISPATCH FAILURE: --link-budget requires a value - run: kernl search --help")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil {
				return p, usagef("KERNL DISPATCH FAILURE: --link-budget needs a non-negative integer, got %q", args[i])
			}
			if n < 0 {
				return p, usagef("KERNL DISPATCH FAILURE: --link-budget must be non-negative, got %d", n)
			}
			if n >= p.limit {
				return p, usagef("KERNL DISPATCH FAILURE: --link-budget %d leaves no slot for the content hits it walks out from (limit %d)", n, p.limit)
			}
			p.linkBudget = &n
		case arg == "--exclude":
			if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "-") {
				return p, usagef("KERNL DISPATCH FAILURE: --exclude requires a value - run: kernl search --help")
			}
			i++
			p.excludeID = args[i]
		case strings.HasPrefix(arg, "-"):
			return p, usagef("KERNL DISPATCH FAILURE: unknown search flag %q%s - valid: --json, --limit <n>, --for-linking, --link-budget <n>, --exclude <id>",
				arg, didYouMean(arg, []string{"--json", "--limit", "--for-linking", "--link-budget", "--exclude"}))
		default:
			topicWords = append(topicWords, arg)
		}
	}
	// Decided after the loop so that flag order cannot matter. Refused rather
	// than ignored: the question path would return the note the caller excluded.
	if p.excludeID != "" && !p.forLinking {
		return p, usagef("KERNL DISPATCH FAILURE: --exclude requires --for-linking - add --for-linking or drop --exclude")
	}
	p.topic = strings.Join(topicWords, " ")
	return p, nil
}

// runPlan shows the substrate-aware planning context for a topic: the vault
// notes the DA planner would automatically have in scope. This is the keystone
// seam made visible from the CLI - "you're about to plan X, here are your notes
// on it" - no hunting, no manual paste.
func runPlan(configPath string, args []string) error {
	pa, err := parsePlanArgs(args)
	if err != nil {
		return err
	}
	if pa.topic == "" {
		return usagef("KERNL DISPATCH FAILURE: search requires a topic - run: kernl search \"caching strategy\"")
	}
	seed := pa.topic

	cfg, err := loadCLIConfig(configPath)
	if err != nil {
		return err
	}
	a, err := app.NewApp(cfg)
	if err != nil {
		return wrapLoud("creating app", err)
	}
	defer a.Close()

	// Link suggestion scores the same signal differently, because its seed is a
	// whole note rather than a question. Exposing that here is what lets the
	// mechanism be measured from outside: an instrument that had to write a note
	// to see the candidates would change the corpus it is measuring.
	//
	// --link-budget is the sweep surface, and the reason it exists rather than an
	// environment variable: the budget is a measured value that ages with the
	// graph's density, so re-reading the curve has to be one command away or the
	// warning on config.PlanningConfig is a warning nobody can act on. This verb
	// opens the graph in process, so a sweep touches no running server.
	linkBudget := cfg.Planning.LinkBudgetOrDefault()
	if pa.linkBudget != nil {
		linkBudget = *pa.linkBudget
	}
	build := func(ctx context.Context, seed string, limit int) ([]planning.ContextNote, error) {
		if pa.forLinking {
			return planning.BuildContextForLinking(ctx, a.Graph, seed, limit, linkBudget, pa.excludeID)
		}
		return planning.BuildContext(ctx, a.Graph, seed, limit)
	}
	notes, err := build(context.Background(), seed, pa.limit)
	if err != nil {
		return fmt.Errorf("building planning context: %w", err)
	}

	if pa.asJSON {
		return json.NewEncoder(os.Stdout).Encode(newPlanOutput(seed, notes))
	}

	if len(notes) == 0 {
		fmt.Printf("No vault notes found relevant to %q yet.\n", seed)
		return nil
	}

	fmt.Printf("Planning context for %q - %d relevant note(s) the DA would have in scope:\n\n", seed, len(notes))
	for i, n := range notes {
		fmt.Printf("%d. %s  [%s]\n   %s\n", i+1, n.Title, n.Via, n.Snippet)
	}
	return nil
}

// planOutput is the machine contract for `kernl plan --json`: one camelCase
// object (not JSONL) so a single json.Unmarshal captures the whole answer.
type planOutput struct {
	Topic string     `json:"topic"`
	Notes []planNote `json:"notes"`
}

type planNote struct {
	ID      string  `json:"id"`
	Title   string  `json:"title"`
	Via     string  `json:"via"`
	Type    string  `json:"type"`
	Snippet string  `json:"snippet"`
	Path    *string `json:"path"` // null for via=claim: a claim has no file on disk
}

func newPlanOutput(topic string, notes []planning.ContextNote) planOutput {
	out := planOutput{Topic: topic, Notes: make([]planNote, 0, len(notes))}
	for _, n := range notes {
		out.Notes = append(out.Notes, planNote{
			ID: n.ID, Title: n.Title, Via: n.Via, Type: n.Type, Snippet: n.Snippet, Path: n.Path,
		})
	}
	return out
}
