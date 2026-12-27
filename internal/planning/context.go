// Package planning builds substrate-aware planning context: given a seed
// (the topic the user is about to brainstorm or plan), it pulls the relevant
// notes from the vault so they can be injected into the DA planner's context.
// This is Kernl's keystone seam - notes feed the planner automatically instead
// of being hunted down and pasted by hand.
package planning

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/gabrielassisxyz/kernl/internal/graph"
	"github.com/gabrielassisxyz/kernl/internal/graph/nodes"
	"github.com/gabrielassisxyz/kernl/internal/graph/relate"
	"github.com/gabrielassisxyz/kernl/internal/graph/search"
	"github.com/gabrielassisxyz/kernl/internal/memory"
)

// maxContextClaims caps how many memory claims supplement the notes in a single
// planning context, so claims enrich rather than dominate the retrieved set.
const maxContextClaims = 4

// contextTypes are the node types BuildContext retrieves: notes, tasks, projects
// and bookmarks. A task's reasoning lives in its description and a project's in its
// description, both FTS-indexed, so they are planning context alongside notes.
//
// A bookmark is here and deliberately absent from linkTypes below, and the two
// decisions are the same one seen from opposite ends. Its text has always been in
// the index - Bookmark.FTSFields carries title, description, excerpt and tags - but
// nothing ever asked for the type, so it was reachable by nobody. Measured
// 2026-08-20: 57 of the 66 live bookmarks carry a description, and a query built
// from the words of one of those descriptions returned eight notes and not the
// bookmark that contains the sentence.
//
// It answers questions and cannot be a link candidate, because a wikilink needs a
// file to point at and a bookmark has none. That is the cut kernl #279 drew for
// tasks and projects, applied to the type that arrived after it.
var contextTypes = []string{"note", "task", "project", "bookmark"}

// linkTypes are the node types the LINKING path retrieves. A link candidate has
// to be something a wikilink can point at, and only a note has a file, so a task
// or a project reaching the candidate list is a slot spent on a target that will
// be discarded before the writer ever sees it.
//
// Filtering after retrieval is not the same thing and was measured: with tasks
// and projects in the ranking, 20 thin companion notes were offered an average of
// 4.7 candidates of the 8 asked for, and one was offered none. Worse, the ranking
// collapses a task and its companion note into one slot; when the task wins that
// slot the note is marked seen, so dropping the task afterwards loses BOTH halves
// and no amount of over-fetching brings the note back. Retrieving notes only is
// the fix that reaches that case.
var linkTypes = []string{"note"}

// stopwords are common words dropped from a planning seed before retrieval, so
// the content signal keys on the meaningful terms.
//
// Both languages, and the Portuguese half is not symmetry for its own sake. A note is
// scored by HOW MANY distinct seed terms it matches, so every word left in the seed counts
// the same whether it is "navegação" or "sobre". The vault and the questions asked of it are
// mostly Portuguese, so an English-only list left four or five junk terms in a typical
// question and handed the top slots to whichever notes happened to contain them. Measured on
// 2026-08-19: "o que já foi decidido sobre navegação de notas" kept que, já, foi and sobre as
// salient terms and did not return its target at any depth up to 40; the same question with
// those words removed returned it at rank 2.
var stopwords = map[string]bool{
	// en
	"the": true, "and": true, "for": true, "should": true, "with": true,
	"how": true, "what": true, "why": true, "this": true, "that": true,
	"are": true, "was": true, "but": true, "not": true, "you": true,
	"can": true, "our": true, "out": true, "use": true, "into": true,
	"a": true, "an": true, "of": true, "to": true, "in": true, "is": true,
	"do": true, "we": true, "it": true, "on": true, "or": true, "be": true,
	// pt
	"que": true, "qual": true, "quais": true, "quando": true, "onde": true,
	"como": true, "por": true, "para": true, "com": true, "sem": true,
	"uma": true, "uns": true, "umas": true, "dos": true, "das": true,
	"nos": true, "nas": true, "aos": true, "ele": true, "ela": true,
	"eles": true, "elas": true, "isso": true, "esse": true, "essa": true,
	"este": true, "esta": true, "isto": true, "aquele": true, "aquela": true,
	"foi": true, "ser": true, "sao": true, "são": true,
	"est": true, "está": true, "estao": true, "estão": true, "tem": true,
	"têm": true, "ter": true, "havia": true, "sobre": true, "entre": true,
	"mais": true, "menos": true, "muito": true, "pouco": true, "todo": true,
	"toda": true, "todos": true, "todas": true, "não": true, "nao": true,
	"sim": true, "meu": true, "minha": true, "seu": true, "sua": true,
	"nosso": true, "nossa": true, "vai": true, "vou": true, "fica": true,
	"ficar": true, "fazer": true, "faz": true, "pode": true, "deve": true,
	"já": true, "jah": true, "ainda": true, "agora": true, "depois": true,
	"antes": true, "aqui": true, "ali": true, "lá": true, "eu": true,
	"coisa": true, "coisas": true,

	// The functional tail, added 2026-08-20. These are the words a seed carries because
	// it is a sentence, not because it is about anything: quantifiers, connectives,
	// hedges and positions. Document frequency measured over the 823 notes in the vault -
	// "então" matches 19.1% of them, "nada" 17.5%, "porque" 17.4%, "mesmo" 17.1% - and
	// under term counting each of those weighs exactly what "zfs" weighs.
	//
	// Words that are functional in one reading and content in another are deliberately
	// NOT here, however common: vez (20.7%), primeiro (14.9%), forma (12.2%), parte,
	// lugar, ponto, ordem, caso, ideia, lado, modo, jeito, dado. "dado" is the clearest
	// of them - it is the Portuguese for a datum, in a vault that talks about data.
	// A stopword list earns its keep by dropping words nobody could be searching for;
	// one word of real content dropped costs more than ten function words kept.
	// en
	"each": true, "some": true, "every": true, "while": true, "whose": true,
	"may": true, "also": true, "then": true, "than": true, "both": true,
	"other": true, "another": true, "such": true, "only": true, "just": true,
	"even": true, "still": true, "many": true, "few": true,
	// pt
	"contra": true, "abaixo": true, "acima": true, "seria": true,
	"provavelmente": true, "talvez": true, "apenas": true, "mesmo": true,
	"dentro": true, "fora": true, "algum": true, "outro": true,
	"sempre": true, "nunca": true, "quase": true, "entao": true, "então": true,
	"assim": true, "porque": true, "enquanto": true, "embora": true,
	"desde": true, "alguem": true, "alguém": true, "ninguem": true,
	"ninguém": true, "tudo": true, "nada": true, "veio": true, "vem": true,
	"cada": true,
}

// salientTerms splits a seed into lowercased, de-duplicated content terms,
// dropping stopwords and very short tokens.
func salientTerms(seed string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range strings.Fields(strings.ToLower(seed)) {
		t := strings.Trim(raw, ".,;:!?\"'()[]{}")
		if len(t) < 3 || stopwords[t] || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}

// ContextNote is one vault note surfaced as planning context.
type ContextNote struct {
	ID      string  `json:"id"`
	Title   string  `json:"title"`
	Snippet string  `json:"snippet"`
	Score   float64 `json:"score"`
	// matches is the number of distinct seed terms the node matched, and weight
	// is what those terms were worth once rarity is priced in. Both are
	// unexported because they are ranking details, not part of the wire
	// contract: the sort ranks by weight, and Score (weight minus a bestRank
	// adjustment) cannot recover either raw figure.
	matches int
	weight  float64
	Via     string `json:"via"` // "content" (FTS), "linked" (structural), or "claim" (memory claim)
	// Type is the node's type: "note", "task", "project", or "memory_claim".
	// It lets a consumer tell a note from a task without guessing from a path.
	Type string `json:"type"`
	// Path is the note's vault path, resolved from the reconciler's cache. It
	// is nil - serialized as JSON null - when the node has no file on disk. A
	// claim is not a note that lost its file; it is a different kind of thing
	// that never had one. nil is deliberate: an empty string would be
	// indistinguishable from "I failed to resolve the path", a real failure
	// mode in this system, and an omitted key would break consumers that
	// branch on the field's presence.
	Path *string `json:"path"`
}

const snippetLen = 240

// BuildContext returns the notes most relevant to seed, newest signal first.
// It fuses two signals: full-text content match against the seed (topical) and,
// when seed is itself a node id, structural relatedness (links/tags/sources).
// Content match is what makes a fresh topic surface the right notes - structural
// relevance alone cannot, since a new topic shares no edges yet.
//
// Notes the DA authored (origin "da" - its own briefings) are never returned.
// They are derivatives of the user's captures, and feeding them back as "what
// the user knows" closes a loop the knowledge base does not survive: the inbox
// classifier began proposing that captures be merged into "Briefing:" notes the
// DA had generated from those very captures. The exclusion lives here, at the
// one seam where a note is retrieved as knowledge, rather than at each caller  -
// the rule is a property of the note, not of who is asking.
func BuildContext(ctx context.Context, g *graph.Graph, seed string, limit int) ([]ContextNote, error) {
	return buildContext(ctx, g, seed, limit, scoringFor(seed), contextTypes, 0, "")
}

// BuildContextForLinking is BuildContext narrowed to what a wikilink can point
// at, with slots reserved for the edge expansion. A note being linked is always a
// document - the seed is the note's own body - so it never consults scoringFor and
// always prices length. Measured on 2026-08-19 over the 282 note-to-note links
// somebody made by reading: term counting offered one machine log in 40 of 40
// queries whatever the subject and left 40% of notes without any of the links they
// actually have; pricing length took that to 22% and doubled link recall from
// 0.277 to 0.545.
//
// linkBudget is how many slots are reserved for the edge expansion; see
// config.PlanningConfig, which owns the value, the curve it was measured on and
// the warning against changing it without taking a reading.
//
// excludeID names the node being linked from, empty for none. It has to be left
// out here rather than filtered by the caller: it is the best match for its own
// body, so by the time results exist it has already seeded the expansion with its
// own neighbours.
//
//	notes, err := BuildContextForLinking(ctx, g, note.Body, 8, 3, note.ID)
func BuildContextForLinking(ctx context.Context, g *graph.Graph, seed string, limit int, linkBudget int, excludeID string) ([]ContextNote, error) {
	return buildContext(ctx, g, seed, limit, scoreByLengthNormalizedRank, linkTypes, linkBudget, excludeID)
}

// proseSeedTerms is the query width above which a seed is treated as a document
// rather than a question. See scoringFor for what that decides and what it cost
// to find out.
const proseSeedTerms = 16

// scoringFor picks how a content hit is weighted, and the seed's width is the
// only input because it is the only thing the two weightings disagree about.
//
// A seed of a handful of terms leaves term counting nearly binary, and the note
// that holds the answer is often a long one - a machine log, a week plan - so
// pricing document length buries the very answer being asked for. A seed of
// hundreds of terms inverts it: against that vocabulary almost every long
// document matches something, term counting degenerates into "whichever document
// is biggest", and a handful of them win every query whatever the subject.
//
// Both halves are measured, on the two instruments in llm-workflow, over two
// builds of 3c916a0 differing only in this choice.
//
// Short seeds, the three fixed question sets (median 11 to 12 words). Pricing
// length is a clear loss: easy recall@5 1.000 to 0.925 and nDCG 0.978 to 0.836,
// hard recall@5 0.500 to 0.250. Four answers that were returned at rank 1 stopped
// being returned at all, and nine of easy's 40 questions moved down.
//
// Document seeds, bin/tail-recall, 40 note bodies of at least 100 tokens scored
// against the links a reader made. Pricing length roughly doubles everything:
// recall@8 0.333 to 0.678, nDCG 0.302 to 0.650, the share of notes offered none
// of their links 25% to 12.5%. Concentration falls 0.634 to 0.178 - one machine
// log was being offered in 40 of 40 queries, and the most-offered node now
// appears in 8. Paired per seed: 23 better, 3 worse, 14 unchanged.
//
// The threshold itself is the part that is NOT measured, and 16 is a choice
// rather than a reading. The two populations are 20x apart with nothing between
// them: every question in the sets stays under it, every prose body sits far
// above it. Anywhere in roughly 10 to 40 salient terms satisfies both
// measurements equally, so moving it inside that band cannot be justified by
// either instrument, and moving it outside contradicts one of them. What would
// settle it is a set of mid-length seeds, which no instrument here produces.
func scoringFor(seed string) scoring {
	if len(salientTerms(seed)) > proseSeedTerms {
		return scoreByLengthNormalizedRank
	}
	return scoreByTermCount
}

// linkedSeeds is how many of the best content hits get expanded. Past a few, the hits are
// no longer good enough for their neighbours to be worth a slot.
//
// Compiled, unlike the budget, and deliberately not a config key. It was measured on
// 2026-08-21 and the answer is that it is not a lever, so exposing it would offer a knob
// that moves nothing:
//
//	seeds    1      2      3      5      8
//	cohort   0.840  0.853  0.840  0.827  0.827
//	live     0.761  0.761  0.761  -      0.761
//
// On the live population every value is byte-identical, and the mechanism is visible in
// the walk below: it consults seeds IN ORDER and stops as soon as the budget is full, so
// a single content hit whose neighbours fill three slots makes every later seed dead code.
// On the dense cohort the whole 8x range moves two links out of 75, in no monotone
// direction - up at 2, down at 5 - which is the size of a different sample rather than of
// an effect.
//
// It stays at 3 for that reason. Two scored one link higher on one population and lower on
// nothing, which is not enough to move a constant: a value picked that way is a guess
// wearing a measured value's clothes, which is the standard config.PlanningConfig sets.
//
// This also bounds the neighbour ORDERING question that shipped beside it. Changing the
// seed count changes the entire candidate pool the walk chooses from, and that moved
// recall by at most two links; whatever order relate.RelatedTo returns neighbours in has
// no more headroom than that. The budget is the lever here, and it has its own curve.
const linkedSeeds = 3

// linkedNote loads a node reached by expansion as a context note, or reports that it is not
// eligible. It applies exactly the filters the content path applies - the retrieved types,
// the origin-prep exclusion that stops the assistant being fed its own briefings back as
// knowledge, and the finished-work exclusion - because a note that content match would have
// refused does not become admissible by being adjacent to one that matched.
func linkedNote(tx *graph.ReadTx, id string, types []string) (ContextNote, bool) {
	surface, err := fetchNodeSurface(tx, id)
	if err != nil {
		return ContextNote{}, false
	}
	if !slices.Contains(types, surface.typ) {
		return ContextNote{}, false
	}
	if surface.typ == "note" && surface.origin == nodes.OriginPrep {
		return ContextNote{}, false
	}
	if excludedByState(surface.typ, surface.status) {
		return ContextNote{}, false
	}
	path, err := notePath(tx, id)
	if err != nil {
		return ContextNote{}, false
	}
	return ContextNote{
		ID: id, Title: surface.title, Snippet: surface.snippet,
		Via: "linked", Type: surface.typ, Path: path,
	}, true
}

// scoring says what a matched term is worth to a node.
type scoring int

const (
	// scoreByTermCount gives every matched term the same worth, so a node ranks
	// by how many distinct seed terms it matched.
	scoreByTermCount scoring = iota
	// scoreByLengthNormalizedRank uses the bm25 rank FTS5 returns for the term,
	// which already prices how rare the term is and how long the document is.
	scoreByLengthNormalizedRank
)

// termScore is what one matched term is worth under a given scoring.
//
// FTS5 ranks lower-is-better and returns a negative number, so the sign flips for
// the normalized scoring and the caller sums. Measured on a 202-document table with
// one short and one long document both holding a rare term: the short one ranks
// -5.71 and the long one -0.12, a factor of forty-seven for the same word.
func termScore(how scoring, rank float64) float64 {
	if how == scoreByLengthNormalizedRank {
		return -rank
	}
	return 1
}

func buildContext(ctx context.Context, g *graph.Graph, seed string, limit int, how scoring, types []string, linked int, excludeID string) ([]ContextNote, error) {
	if limit <= 0 {
		limit = 8
	}
	seed = strings.TrimSpace(seed)
	if seed == "" {
		return []ContextNote{}, nil
	}

	out := make([]ContextNote, 0, limit)
	// Marked seen from the start, so no signal below can give it a slot or walk
	// out from it. No node has an empty id, so "" excludes nothing.
	seen := map[string]bool{excludeID: true}

	err := g.DoRead(ctx, func(tx *graph.ReadTx) error {
		// 1. Content signal. search.Search treats its argument as an exact
		// phrase, so a natural-language seed would match nothing. Instead, split
		// the seed into salient terms, search each, and rank notes by how many
		// distinct terms they match (OR semantics with a relevance bias).
		type agg struct {
			title    string
			matches  int
			weight   float64
			bestRank float64
		}
		scored := map[string]*agg{}
		for _, term := range salientTerms(seed) {
			hits, err := search.Search(ctx, tx, term, search.WithTypes(types...))
			if err != nil {
				continue // a single bad term must not sink the whole retrieval
			}
			for _, h := range hits {
				a := scored[h.NodeID]
				if a == nil {
					a = &agg{title: h.Title, bestRank: h.Rank}
					scored[h.NodeID] = a
				}
				a.matches++
				a.weight += termScore(how, h.Rank)
				if h.Rank < a.bestRank {
					a.bestRank = h.Rank
				}
			}
		}

		ranked := make([]ContextNote, 0, len(scored))
		for id, a := range scored {
			surface, err := fetchNodeSurface(tx, id)
			if err != nil {
				return fmt.Errorf("planning: node surface: %w", err)
			}
			// Notes the DA authored (origin "prep") are never returned: see
			// BuildContext. Tasks and projects carry no origin, so the check
			// applies to notes only.
			if surface.typ == "note" && surface.origin == nodes.OriginPrep {
				continue
			}
			if excludedByState(surface.typ, surface.status) {
				continue
			}
			path, err := notePath(tx, id)
			if err != nil {
				return fmt.Errorf("planning: note path: %w", err)
			}
			ranked = append(ranked, ContextNote{
				ID: id, Title: a.title, Snippet: surface.snippet,
				Score: a.weight - a.bestRank/1000, Via: "content",
				Type: surface.typ, Path: path, matches: a.matches, weight: a.weight,
			})
		}
		// Rarest vocabulary first. On a tie, a note beats an entity:
		// a task/project and its companion note are two nodes about one thing,
		// and the note is the canonical representation whose body carries the
		// fuller reasoning. FTS rank breaks the remaining ties.
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].weight != ranked[j].weight {
				return ranked[i].weight > ranked[j].weight
			}
			if (ranked[i].Type == "note") != (ranked[j].Type == "note") {
				return ranked[i].Type == "note"
			}
			return ranked[i].Score > ranked[j].Score
		})
		// The expansion's slots are taken from the content budget, never added to it,
		// and it can never take the last one: an expansion with no content hit to walk
		// out from has nothing to do.
		// The expansion can never take the last slot: with no content hit to walk out
		// from it has nothing to do.
		reserved := linked
		if reserved >= limit {
			reserved = limit - 1
		}
		contentSlots := limit - reserved
		var topContent []string
		// The content the reservation displaced, held back rather than dropped. It is
		// deliberately NOT marked seen: a note the expansion could reach must not be
		// blocked by a content hit that is not going to be returned anyway.
		var spare []ContextNote

		for _, n := range ranked {
			if len(out)+len(spare) >= limit {
				break
			}
			if seen[n.ID] {
				continue
			}
			if len(out) >= contentSlots {
				spare = append(spare, n)
				continue
			}
			// A task/project and its companion note are two nodes about one
			// thing and must not occupy two slots. Iterating in score order,
			// the first of the pair reached is the higher-scoring; mark its
			// companion seen so the lower-scoring half is skipped.
			partner, err := companionPartner(tx, n.ID, n.Type)
			if err != nil {
				return fmt.Errorf("planning: companion: %w", err)
			}
			seen[n.ID] = true
			if partner != "" {
				seen[partner] = true
			}
			out = append(out, n)
			if len(topContent) < linkedSeeds {
				topContent = append(topContent, n.ID)
			}
		}

		// 1b. Edge expansion, on the linking path only.
		//
		// The structural signal below only ever runs when the seed is itself a node id,
		// which a question never is, so a note one edge away from a good content hit was
		// unreachable however relevant it was. This walks out from the best content hits
		// instead.
		//
		// Measured 2026-08-19, it returned nothing at all, and the cause was the corpus
		// rather than the code: the neighbours of a note were its own task and project,
		// and only 106 of 808 notes reached another note. After the retroactive link pass
		// of 2026-08-20 that is 584 of 817, and 282 note-to-note edges are 1210. This is
		// the same experiment against a graph that can finally be walked.
		//
		// The linking path only, which is a decision and not an oversight. The whole curve
		// was measured through link recall, which reads the tail the expansion rewrites;
		// the three question sets came back byte-identical with it on, because recall@5,
		// MRR and nDCG all read the head. That is no evidence rather than no harm, so the
		// question path has no measured number to ship on. It also has the callers that
		// can least afford the reservation - ingest resolves against a limit of 5, the
		// inbox classifier against 6, so three reserved slots would hand half the window
		// to adjacency on paths nothing has measured, and a classifier starved of content
		// fails silently. BuildContext passes 0 until an instrument that can see the tail
		// says otherwise.
		var expanded []ContextNote
		if reserved > 0 {
			for _, src := range topContent {
				if len(expanded) >= reserved {
					break
				}
				ids, err := relate.RelatedTo(ctx, tx, src, reserved)
				if err != nil {
					continue // one bad expansion must not sink the whole retrieval
				}
				for _, id := range ids {
					if len(expanded) >= reserved || seen[id] {
						continue
					}
					n, ok := linkedNote(tx, id, types)
					if !ok {
						continue
					}
					// The companion dedup applies here too: reaching a task by an edge
					// must not put its companion note in the next slot.
					partner, err := companionPartner(tx, id, n.Type)
					if err != nil {
						return fmt.Errorf("planning: companion: %w", err)
					}
					seen[id] = true
					if partner != "" {
						seen[partner] = true
					}
					expanded = append(expanded, n)
				}
			}
		}
		// What the walk could not spend goes back to the content it displaced, rather
		// than being lost. The reservation used to be charged whether or not the
		// expansion could fill it, and it frequently could not - measured on the live
		// population, 320 slots used at budget 0 against 293 at 3. At a small limit that
		// is fatal rather than wasteful: at a fetch of 4 it left one content slot, the
		// note being written took it, and the self-exclusion dropped it, for zero
		// candidates.
		//
		// Holding the displaced content back unseen, rather than deducting from a list
		// already built, is what keeps this from costing recall. A content hit the walk
		// could also reach must not block it: with the displaced notes marked seen, the
		// walk skipped them, returned fewer neighbours, and those notes then lost their
		// slots anyway. Measured, that spelling scored 0.727 against 0.761 for this one
		// on the same sample - the same number the curve was read at, now without the
		// wasted slots.
		for _, n := range spare {
			if len(out)+len(expanded) >= limit {
				break
			}
			if seen[n.ID] {
				continue
			}
			partner, err := companionPartner(tx, n.ID, n.Type)
			if err != nil {
				return fmt.Errorf("planning: companion: %w", err)
			}
			seen[n.ID] = true
			if partner != "" {
				seen[partner] = true
			}
			out = append(out, n)
		}
		out = append(out, expanded...)

		// 2. Structural signal: if the seed is a node id, fold in its neighbours.
		if seed != excludeID && isNodeID(tx, seed) {
			ids, err := relate.RelatedTo(ctx, tx, seed, limit)
			if err != nil {
				return fmt.Errorf("planning: relate: %w", err)
			}
			for _, id := range ids {
				if len(out) >= limit || seen[id] {
					continue
				}
				surface, err := fetchNodeSurface(tx, id)
				if errors.Is(err, sql.ErrNoRows) {
					continue // a neighbour deleted between relate and here
				}
				if err != nil {
					return fmt.Errorf("planning: node surface: %w", err)
				}
				if !slices.Contains(types, surface.typ) {
					continue
				}
				if surface.typ == "note" && surface.origin == nodes.OriginPrep {
					continue
				}
				if excludedByState(surface.typ, surface.status) {
					continue
				}
				partner, err := companionPartner(tx, id, surface.typ)
				if err != nil {
					return fmt.Errorf("planning: companion: %w", err)
				}
				seen[id] = true
				if partner != "" {
					seen[partner] = true
				}
				path, err := notePath(tx, id)
				if err != nil {
					return fmt.Errorf("planning: note path: %w", err)
				}
				out = append(out, ContextNote{ID: id, Title: surface.title, Snippet: surface.snippet, Via: "linked", Type: surface.typ, Path: path})
			}
		}

		// 3. Memory signal: surface active (non-refuted) claims matching the
		// seed's salient terms. Claims supplement notes - they get their own
		// capped budget so they cannot crowd out the topical/structural notes.
		claims, err := matchClaims(ctx, tx, seed)
		if err != nil {
			return fmt.Errorf("planning: claims: %w", err)
		}
		for _, c := range claims {
			if seen[c.ID] {
				continue
			}
			out = append(out, ContextNote{
				ID: c.ID, Title: c.Title, Snippet: truncateSnippet(c.Statement), Via: "claim",
				Type: "memory_claim",
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// matchClaims returns the active memory claims most relevant to seed, ranked by
// how many of the seed's salient terms they match (FTS over claim title,
// statement and tags), with refuted claims filtered out and the result capped
// at maxContextClaims. It mirrors the content-signal aggregation used for notes.
func matchClaims(ctx context.Context, tx *graph.ReadTx, seed string) ([]*nodes.MemoryClaim, error) {
	type agg struct {
		matches  int
		bestRank float64
	}
	scored := map[string]*agg{}
	for _, term := range salientTerms(seed) {
		hits, err := search.Search(ctx, tx, term, search.WithTypes("memory_claim"))
		if err != nil {
			continue // a single bad term must not sink the whole retrieval
		}
		for _, h := range hits {
			a := scored[h.NodeID]
			if a == nil {
				a = &agg{bestRank: h.Rank}
				scored[h.NodeID] = a
			}
			a.matches++
			if h.Rank < a.bestRank {
				a.bestRank = h.Rank
			}
		}
	}
	if len(scored) == 0 {
		return nil, nil
	}

	ids := make([]string, 0, len(scored))
	for id := range scored {
		ids = append(ids, id)
	}
	// Most distinct terms matched first; FTS rank breaks ties.
	sort.Slice(ids, func(i, j int) bool {
		ai, aj := scored[ids[i]], scored[ids[j]]
		if ai.matches != aj.matches {
			return ai.matches > aj.matches
		}
		return ai.bestRank < aj.bestRank
	})

	ranked := make([]*nodes.MemoryClaim, 0, len(ids))
	for _, id := range ids {
		c, err := nodes.GetMemoryClaim(ctx, tx, id)
		if err != nil {
			continue // tolerate a claim that vanished between FTS hit and load
		}
		ranked = append(ranked, c)
	}

	active, err := memory.FilterRefuted(ctx, tx, ranked)
	if err != nil {
		return nil, err
	}
	if len(active) > maxContextClaims {
		active = active[:maxContextClaims]
	}
	return active, nil
}

// nodeSurface is the planning-relevant surface of a node: its title, type,
// status (empty for notes), origin (empty for non-notes), and snippet text -
// the body for a note, the description for a task or project, since that is
// the text FTS indexed for each.
type nodeSurface struct {
	title   string
	typ     string
	status  string
	origin  string
	snippet string
}

// fetchNodeSurface reads a node's planning surface in one query. It returns
// sql.ErrNoRows when the node does not exist (deleted between discovery and
// here), which the structural signal treats as "skip" and the content signal
// never sees because search already filters deleted nodes.
func fetchNodeSurface(tx *graph.ReadTx, nodeID string) (nodeSurface, error) {
	var title, typ string
	var status, body, desc, origin sql.NullString
	err := tx.QueryRow(`
		SELECT title, type,
		       json_extract(attrs, '$.status'),
		       json_extract(attrs, '$.body'),
		       json_extract(attrs, '$.description'),
		       json_extract(attrs, '$.origin')
		FROM nodes WHERE id = ? AND deleted_at IS NULL`, nodeID,
	).Scan(&title, &typ, &status, &body, &desc, &origin)
	if err != nil {
		return nodeSurface{}, err
	}
	text := body.String
	if typ != "note" {
		text = desc.String
	}
	return nodeSurface{
		title: title, typ: typ, status: status.String,
		origin: origin.String, snippet: truncateSnippet(text),
	}, nil
}

// excludedByState reports whether a node's status marks it as finished work
// that must not feed planning context: a done or closed task, or an archived
// project. Finished work is not context for planning the next thing; it would
// arrive as pure noise.
func excludedByState(typ, status string) bool {
	switch typ {
	case "task":
		return status == nodes.TaskStatusDone || status == nodes.TaskStatusClosed
	case "project":
		return status == "archived"
	}
	return false
}

// companionPartner returns the id of the node's companion - the entity a
// companion note describes, or the note describing an entity - or "" when the
// node has none. The relationship is the links_to edge the wikilink resolver
// writes when it resolves the [[entity|title]] link in a companion note's body
// (see internal/vault/reconcile): a note links to its entity, an entity is
// linked from its companion note.
func companionPartner(tx *graph.ReadTx, nodeID, typ string) (string, error) {
	var partner string
	var err error
	if typ == "note" {
		// Bookmark belongs in this list for the same reason task and project do: it
		// has a companion note, so the pair is two nodes about one thing. Leaving it
		// out is not a missing nicety - the note is usually the higher-scoring half,
		// and reaching it first without marking the bookmark seen spends two slots of
		// a budget of eight on one subject.
		err = tx.QueryRow(`
			SELECT dst FROM edges
			WHERE src = ? AND label = 'links_to'
			  AND dst IN (SELECT id FROM nodes WHERE type IN ('task','project','bookmark') AND deleted_at IS NULL)
			LIMIT 1`, nodeID).Scan(&partner)
	} else {
		err = tx.QueryRow(`
			SELECT src FROM edges
			WHERE dst = ? AND label = 'links_to'
			  AND src IN (SELECT id FROM nodes WHERE type = 'note' AND deleted_at IS NULL)
			LIMIT 1`, nodeID).Scan(&partner)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return partner, nil
}

func isNodeID(tx *graph.ReadTx, s string) bool {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM nodes WHERE id = ?`, s).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// notePath resolves a note's vault path from the reconciler's cache. It
// returns (nil, nil) when the node has no file on disk (a claim, or a note
// node created without a file), so the JSON contract can distinguish "no file
// by design" (null) from "failed to resolve" (an error). Any other query
// failure is returned to the caller rather than silently serialized as null.
func notePath(tx *graph.ReadTx, nodeID string) (*string, error) {
	var p string
	err := tx.QueryRow(`SELECT path FROM note_paths WHERE uuid = ?`, nodeID).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// truncateSnippet collapses whitespace and caps text at snippetLen, appending
// an ellipsis when truncated. Shared by note bodies and claim statements.
func truncateSnippet(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) > snippetLen {
		return strings.TrimSpace(text[:snippetLen]) + "…"
	}
	return text
}
