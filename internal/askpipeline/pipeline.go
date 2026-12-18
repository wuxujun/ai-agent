package askpipeline

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	llmcore "github.com/wuxujun/ai-agent/internal/llm"
	"github.com/wuxujun/ai-agent/internal/logger"
	"github.com/wuxujun/ai-agent/internal/types"
)

var log = logger.Component("askpipeline")

// ErrAllSourcesFailed means every enabled source returned an error in the
// first round, so no evidence could be gathered at all.
var ErrAllSourcesFailed = errors.New("all ask sources failed")

const NoEvidenceAnswer = "未检索到相关资料，暂时无法回答。"

type Request struct {
	Question string
	Sources  []Source
	Options  Options
	LLM      LLM
	// Guard, when set, removes evidence flagged as prompt injection. It runs
	// before any evidence is shown to the review or compose model.
	Guard func(ctx context.Context, items []Evidence) ([]Evidence, types.TokenUsage, error)
	// Expanders fetch fuller text for evidence when review reports gaps.
	Expanders []Expander
	// OnEvent, when set, receives progress events synchronously. It must not
	// block for long; it is never given evidence bodies.
	OnEvent func(Event)
}

// Event is a progress notification. Data never contains evidence text.
type Event struct {
	Type  string         `json:"type"`
	Round int            `json:"round,omitempty"`
	Data  map[string]any `json:"data,omitempty"`
}

const (
	EventRefine   = "refine"
	EventRetrieve = "retrieve"
	EventExpand   = "expand"
	EventReview   = "review"
	EventCompose  = "compose"
	// EventAnswerDelta carries answer text while compose is generating. The
	// concatenated deltas are the model's draft; the final, citation-checked
	// answer is Result.Answer (see compose end event "answer_changed").
	EventAnswerDelta = "answer_delta"
)

// maxExpansions bounds full-text fetches per question.
const maxExpansions = 2

func (req Request) emit(e Event) {
	if req.OnEvent != nil {
		req.OnEvent(e)
	}
}

type RoundReport struct {
	Round int `json:"round"`
	// Expanded counts evidence items whose full text was fetched this round.
	Expanded      int            `json:"expanded,omitempty"`
	Queries       []string       `json:"queries"`
	EvidenceCount map[string]int `json:"evidence_count"`
	// IndexCount counts this round's history hits per Meilisearch index.
	IndexCount  map[string]int `json:"index_count,omitempty"`
	NewEvidence int            `json:"new_evidence"`
	Review      *ReviewReport  `json:"review,omitempty"`
}

type ReviewReport struct {
	Sufficient bool     `json:"sufficient"`
	Coverage   float64  `json:"coverage"`
	Missing    []string `json:"missing"`
}

type Result struct {
	Answer       string            `json:"answer"`
	Confidence   string            `json:"confidence"`
	Citations    []Evidence        `json:"citations"`
	Gaps         []string          `json:"gaps"`
	Rounds       []RoundReport     `json:"rounds"`
	SourceErrors map[string]string `json:"source_errors,omitempty"`
	Usage        types.TokenUsage  `json:"usage"`
	LLMCalls     int               `json:"llm_calls"`
	Supported    bool              `json:"supported"`
	Expansions   int               `json:"expansions"`
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// expandEvidence fetches full text for up to limit of the highest-ranked,
// not-yet-expanded items that an expander accepts. Expanded text is screened
// by the prompt guard like any other retrieved content.
func expandEvidence(ctx context.Context, req Request, pool *evidencePool, opts Options, limit int) int {
	expanded := 0
	for _, ev := range pool.top(opts) {
		if expanded >= limit {
			break
		}
		if ev.Expanded {
			continue
		}
		for _, x := range req.Expanders {
			if !x.CanExpand(ev) {
				continue
			}
			callCtx, cancel := context.WithTimeout(ctx, opts.SourceTimeout)
			text, err := x.Expand(callCtx, ev)
			cancel()
			if err != nil || strings.TrimSpace(text) == "" {
				break
			}
			if req.Guard != nil {
				probe := ev
				probe.Snippet = text
				kept, usage, guardErr := req.Guard(ctx, []Evidence{probe})
				_ = usage
				if guardErr != nil || len(kept) == 0 {
					break
				}
			}
			if pool.expand(ev.Label, text, maxExpandedBytes) {
				expanded++
			}
			break
		}
	}
	return expanded
}

const maxExpandedBytes = 8000

// Run executes refine → retrieve → review (iterating on gaps) → compose.
func Run(ctx context.Context, req Request) (*Result, error) {
	question := strings.TrimSpace(req.Question)
	if question == "" {
		return nil, errors.New("question is required")
	}
	if req.LLM == nil {
		req.LLM = DefaultLLM{}
	}
	opts := req.Options.normalized()
	res := &Result{SourceErrors: map[string]string{}}
	pool := newEvidencePool()
	asked := map[string]bool{}
	var previous, missing []string
	var lastReview *reviewOutput

	for round := 1; round <= opts.MaxRounds; round++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// ① Refine
		var refined refineOutput
		usage, err := req.LLM.CallJSON(ctx, SceneRefine, refineSystem, refinePrompt(question, missing, previous), refineSchema, &refined)
		res.addUsage(usage)
		queries := []string{}
		if err == nil {
			queries = cleanList(refined.Queries, 3, 200)
			queries = enforceKeepTerms(queries, cleanList(refined.MustKeepTerms, 10, 100))
		}
		if round > 1 && lastReview != nil {
			queries = append(queries, cleanList(lastReview.NextQueries, 3, 200)...)
		}
		if round == 1 && len(queries) == 0 {
			queries = []string{truncateRunes(oneLine(question), 200)}
		}
		fresh := make([]string, 0, len(queries))
		for _, q := range cleanList(queries, 4, 200) {
			if key := normalizeQuery(q); !asked[key] {
				asked[key] = true
				fresh = append(fresh, q)
			}
		}
		if len(fresh) == 0 {
			break
		}
		previous = append(previous, fresh...)
		req.emit(Event{Type: EventRefine, Round: round, Data: map[string]any{"queries": fresh}})

		// ② Retrieve (parallel)
		found, counts, failed := retrieve(ctx, req.Sources, fresh, round, opts)
		for name, msg := range failed {
			res.SourceErrors[name] = msg
		}
		if len(failed) > 0 {
			names := make([]string, 0, len(req.Sources))
			for _, s := range req.Sources {
				names = append(names, s.Name())
			}
			log.Warn("ask retrieval had failing sources",
				"task_id", logger.TaskID(ctx), "round", round,
				"sources", names, "failed", failed, "succeeded", counts)
		}
		if round == 1 && len(req.Sources) > 0 && len(failed) == len(req.Sources) {
			log.Error("ask failed: all retrieval sources failed",
				"task_id", logger.TaskID(ctx), "round", round, "queries", len(fresh), "failed", failed)
			return res, ErrAllSourcesFailed
		}
		if req.Guard != nil && len(found) > 0 {
			kept, guardUsage, guardErr := req.Guard(ctx, found)
			res.addUsage(guardUsage)
			if guardErr != nil {
				return res, fmt.Errorf("prompt injection screening failed: %w", guardErr)
			}
			found = kept
		}
		added := pool.add(found)
		report := RoundReport{Round: round, Queries: fresh, EvidenceCount: counts, IndexCount: indexCounts(found), NewEvidence: len(added)}
		retrieveData := map[string]any{"evidence_count": counts, "new_evidence": len(added)}
		if report.IndexCount != nil {
			retrieveData["index_count"] = report.IndexCount
		}
		if len(failed) > 0 {
			retrieveData["source_errors"] = failed
		}
		req.emit(Event{Type: EventRetrieve, Round: round, Data: retrieveData})
		if round > 1 && len(added) == 0 {
			res.Rounds = append(res.Rounds, report)
			break
		}
		if pool.active() == 0 {
			res.Rounds = append(res.Rounds, report)
			continue
		}

		// ③ Review against the ORIGINAL question
		var review reviewOutput
		usage, err = req.LLM.CallJSON(ctx, SceneReview, reviewSystem, reviewPrompt(question, pool.top(opts)), reviewSchema, &review)
		res.addUsage(usage)
		if err != nil {
			res.Rounds = append(res.Rounds, report)
			break
		}
		review.Missing = cleanList(review.Missing, 5, 120)
		if review.Coverage < 0 {
			review.Coverage = 0
		}
		if review.Coverage > 1 {
			review.Coverage = 1
		}
		pool.drop(review.Irrelevant)
		lastReview = &review
		report.Review = &ReviewReport{Sufficient: review.Sufficient, Coverage: review.Coverage, Missing: review.Missing}
		req.emit(Event{Type: EventReview, Round: round, Data: map[string]any{"sufficient": review.Sufficient, "coverage": review.Coverage, "missing": review.Missing}})
		if !(review.Sufficient && review.Coverage >= opts.MinCoverage) && res.Expansions < maxExpansions && len(req.Expanders) > 0 {
			// Before searching again, read the full text of the strongest
			// summary-only items; the gap is often inside a known document.
			if n := expandEvidence(ctx, req, pool, opts, maxExpansions-res.Expansions); n > 0 {
				res.Expansions += n
				report.Expanded = n
				req.emit(Event{Type: EventExpand, Round: round, Data: map[string]any{"expanded": n}})
				var again reviewOutput
				usage, err = req.LLM.CallJSON(ctx, SceneReview, reviewSystem, reviewPrompt(question, pool.top(opts)), reviewSchema, &again)
				res.addUsage(usage)
				if err == nil {
					again.Missing = cleanList(again.Missing, 5, 120)
					again.Coverage = clamp01(again.Coverage)
					pool.drop(again.Irrelevant)
					review = again
					lastReview = &review
					report.Review = &ReviewReport{Sufficient: review.Sufficient, Coverage: review.Coverage, Missing: review.Missing}
					req.emit(Event{Type: EventReview, Round: round, Data: map[string]any{"sufficient": review.Sufficient, "coverage": review.Coverage, "missing": review.Missing, "after_expand": true}})
				}
			}
		}
		res.Rounds = append(res.Rounds, report)
		if review.Sufficient && review.Coverage >= opts.MinCoverage {
			res.Supported = true
			break
		}
		missing = review.Missing
		if len(missing) == 0 {
			missing = []string{"evidence does not fully answer the question"}
		}
	}

	// ④ Compose
	evidence := pool.top(opts)
	if len(evidence) == 0 {
		res.Answer = NoEvidenceAnswer
		res.Confidence = "low"
		res.Gaps = []string{"no relevant evidence found"}
		res.Supported = false
		return res, nil
	}
	gaps := []string{}
	if lastReview != nil && !res.Supported {
		gaps = lastReview.Missing
	}
	var composed composeOutput
	prompt := composePrompt(question, evidence, gaps)
	var usage types.TokenUsage
	var err error
	streamed := ""
	if req.OnEvent != nil {
		req.emit(Event{Type: EventCompose, Data: map[string]any{"phase": "start"}})
		deltas := newDeltaBuffer(func(text string) {
			req.emit(Event{Type: EventAnswerDelta, Data: map[string]any{"text": text}})
		})
		if streaming, ok := req.LLM.(StreamingLLM); ok {
			field := llmcore.NewJSONStringFieldStream("answer", deltas.add)
			usage, err = streaming.CallJSONStream(ctx, SceneCompose, composeSystem, prompt, composeSchema, &composed, field.Write)
		} else {
			usage, err = req.LLM.CallJSON(ctx, SceneCompose, composeSystem, prompt, composeSchema, &composed)
		}
		if err == nil && deltas.total() == "" {
			// Provider did not stream: deliver the draft in one delta so
			// clients handle both cases the same way.
			deltas.add(strings.TrimSpace(composed.Answer))
		}
		deltas.flush()
		streamed = deltas.total()
	} else {
		usage, err = req.LLM.CallJSON(ctx, SceneCompose, composeSystem, prompt, composeSchema, &composed)
	}
	res.addUsage(usage)
	if err != nil {
		return res, fmt.Errorf("compose answer: %w", err)
	}
	finalize(res, composed, evidence, gaps)
	endData := map[string]any{"confidence": res.Confidence, "citations": len(res.Citations)}
	if req.OnEvent != nil {
		endData["phase"] = "end"
		endData["answer_changed"] = strings.TrimSpace(streamed) != strings.TrimSpace(res.Answer)
	}
	req.emit(Event{Type: EventCompose, Data: endData})
	return res, nil
}

func indexCounts(items []Evidence) map[string]int {
	var counts map[string]int
	for _, ev := range items {
		if ev.Index == "" {
			continue
		}
		if counts == nil {
			counts = map[string]int{}
		}
		counts[ev.Index]++
	}
	return counts
}

func (r *Result) addUsage(u types.TokenUsage) {
	r.LLMCalls++
	r.Usage.PromptTokens += u.PromptTokens
	r.Usage.CompletionTokens += u.CompletionTokens
	r.Usage.TotalTokens += u.TotalTokens
}

// enforceKeepTerms drops queries that lost every must-keep term, falling back
// to the terms themselves so exact identifiers are always searched.
func enforceKeepTerms(queries, terms []string) []string {
	if len(terms) == 0 {
		return queries
	}
	out := make([]string, 0, len(queries))
	for _, q := range queries {
		lower := strings.ToLower(q)
		for _, term := range terms {
			if strings.Contains(lower, strings.ToLower(term)) {
				out = append(out, q)
				break
			}
		}
	}
	if len(out) == 0 {
		out = append(out, truncateRunes(strings.Join(terms, " "), 200))
	}
	return out
}

func retrieve(ctx context.Context, sources []Source, queries []string, round int, opts Options) ([]Evidence, map[string]int, map[string]string) {
	type outcome struct {
		name  string
		items []Evidence
		err   error
	}
	results := make(chan outcome, len(sources))
	var wg sync.WaitGroup
	for _, source := range sources {
		wg.Add(1)
		go func(source Source) {
			defer wg.Done()
			sourceQueries := queries
			if mq, ok := source.(multiQuery); !ok || !mq.MultiQuery() {
				sourceQueries = queries[:1]
			}
			var items []Evidence
			var lastErr error
			succeeded := false
			sourceStarted := time.Now()
			for _, q := range sourceQueries {
				callCtx, cancel := context.WithTimeout(ctx, opts.SourceTimeout)
				queryStarted := time.Now()
				found, err := safeSearch(callCtx, source, Query{Text: q, TopK: opts.PerSourceTopK, Round: round})
				timedOut := callCtx.Err() != nil && errors.Is(callCtx.Err(), context.DeadlineExceeded)
				cancel()
				if err != nil {
					lastErr = err
					log.Warn("ask source query failed",
						"task_id", logger.TaskID(ctx), "source", source.Name(), "round", round,
						"query_len", len([]rune(q)), "duration_ms", time.Since(queryStarted).Milliseconds(),
						"timeout_ms", opts.SourceTimeout.Milliseconds(), "timed_out", timedOut,
						"canceled", errors.Is(ctx.Err(), context.Canceled), "error", err)
					continue
				}
				succeeded = true
				items = append(items, found...)
			}
			if !succeeded && lastErr != nil {
				results <- outcome{name: source.Name(), err: lastErr}
				return
			}
			log.Info("ask source completed",
				"task_id", logger.TaskID(ctx), "source", source.Name(), "round", round,
				"queries", len(sourceQueries), "evidence", len(items),
				"duration_ms", time.Since(sourceStarted).Milliseconds())
			results <- outcome{name: source.Name(), items: items}
		}(source)
	}
	wg.Wait()
	close(results)
	var all []Evidence
	counts := map[string]int{}
	failed := map[string]string{}
	collected := make([]outcome, 0, len(sources))
	for o := range results {
		collected = append(collected, o)
	}
	sort.Slice(collected, func(i, j int) bool { return collected[i].name < collected[j].name })
	for _, o := range collected {
		if o.err != nil {
			failed[o.name] = truncateRunes(oneLine(o.err.Error()), 300)
			continue
		}
		counts[o.name] = len(o.items)
		all = append(all, o.items...)
	}
	return all, counts, failed
}

func safeSearch(ctx context.Context, source Source, q Query) (items []Evidence, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("source %s panicked", source.Name())
		}
	}()
	return source.Search(ctx, q)
}

var citationPattern = regexp.MustCompile(`\[(E\d+)\]`)

// finalize keeps only citations that refer to evidence actually supplied and
// downgrades confidence when the model cited anything else or when the review
// never passed.
func finalize(res *Result, composed composeOutput, evidence []Evidence, gaps []string) {
	byLabel := make(map[string]Evidence, len(evidence))
	for _, ev := range evidence {
		byLabel[ev.Label] = ev
	}
	answer := strings.TrimSpace(composed.Answer)
	invalid := false
	answer = citationPattern.ReplaceAllStringFunc(answer, func(match string) string {
		label := strings.Trim(match, "[]")
		if _, ok := byLabel[label]; ok {
			return match
		}
		invalid = true
		return ""
	})
	used := map[string]bool{}
	for _, m := range citationPattern.FindAllStringSubmatch(answer, -1) {
		used[m[1]] = true
	}
	for _, label := range composed.Citations {
		label = strings.ToUpper(strings.TrimSpace(label))
		if _, ok := byLabel[label]; ok {
			used[label] = true
		} else if label != "" {
			invalid = true
		}
	}
	for _, ev := range evidence {
		if used[ev.Label] {
			res.Citations = append(res.Citations, ev)
		}
	}
	confidence := strings.ToLower(strings.TrimSpace(composed.Confidence))
	if confidence != "high" && confidence != "medium" && confidence != "low" {
		confidence = "low"
	}
	if invalid || len(res.Citations) == 0 || !res.Supported {
		confidence = "low"
	}
	res.Answer = answer
	if res.Answer == "" {
		res.Answer = NoEvidenceAnswer
		confidence = "low"
	}
	res.Confidence = confidence
	res.Gaps = cleanList(append(append([]string{}, gaps...), composed.Gaps...), 10, 200)
}
