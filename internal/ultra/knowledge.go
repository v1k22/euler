package ultra

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	knowledgeKindEpisode        = "episode"
	knowledgeKindFact           = "fact"
	knowledgeKindRecipe         = "recipe"
	knowledgeKindFailedApproach = "failed_approach"

	knowledgeMaxGoalRunes       = 120
	knowledgeMaxSummaryRunes    = 280
	knowledgeMaxItemRunes       = 320
	knowledgeMaxEvidenceRefs    = 8
	knowledgeMaxExtractedItems  = 12
	knowledgeDefaultLookupLimit = 10
	knowledgeMaxLookupLimit     = 50
	knowledgeMaxLookupSnippet   = 260
)

var (
	knowledgeSecretTokenRe = regexp.MustCompile(
		`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----` +
			`|\bsk-[A-Za-z0-9_-]{16,}` +
			`|\b(?:pk|sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}` +
			`|\bwhsec_[A-Za-z0-9]{16,}` +
			`|\bgh[pousr]_[A-Za-z0-9_]{16,}` +
			`|\bgithub_pat_[A-Za-z0-9_]{16,}` +
			`|\b(?:AKIA|ASIA)[0-9A-Z]{16}\b` +
			`|\bAIza[0-9A-Za-z_-]{20,}` +
			`|\bxox[baprs]-[0-9A-Za-z-]{10,}` +
			`|\b(?:npm|hf)_[A-Za-z0-9]{16,}` +
			`|\bpypi-[A-Za-z0-9_-]{16,}` +
			`|\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`,
	)
	knowledgeSecretAuthRe = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+([A-Za-z0-9._~+/=-]{12,})`)
	knowledgeSecretURLRe  = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s/@:]+:([^\s/@]+)@[^\s/]+`)
	knowledgeSecretKVRe   = regexp.MustCompile(
		`(?i)(?:^|[\s,{(\["'])([A-Za-z0-9_.-]*(?:api[_-]?key|secret(?:[_-]?key)?|access[_-]?token|refresh[_-]?token|auth[_-]?token|id[_-]?token|private[_-]?key|client[_-]?secret|password|passwd|pwd|db[_-]?pass|signing[_-]?key|encryption[_-]?key|bearer[_-]?token|token))["']?\s*(=|:)\s*["']?([^\s"',;}\])]+)["']?`,
	)
)

type knowledgeExtractedItem struct {
	kind string
	text string
}

type knowledgeRecord struct {
	source     string
	kind       string
	project    string
	taskID     string
	taskTitle  string
	agentID    string
	ref        string
	text       string
	at         int64
	id         string
	searchText string
	score      int
	exactProj  bool
}

// captureEvidence distills a completed Senior handoff into st.Knowledge inside
// the caller's transaction (no store reentry). It records one consolidated
// episode plus any explicitly marked reusable facts, recipes, or failed
// approaches, skipping secrets and deduplicating by normalized content and
// project scope.
func captureEvidence(st *State, a *Agent, task *Task, report string) {
	if st == nil || a == nil || task == nil {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(a.Role), "senior") {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(a.Status), "completed") {
		return
	}
	if !strings.EqualFold(strings.TrimSpace(task.Status), "completed") {
		return
	}
	if owner := strings.TrimSpace(task.Owner); owner != "" && owner != strings.TrimSpace(a.ID) {
		return
	}

	rawReport := strings.TrimSpace(report)
	if rawReport == "" {
		rawReport = strings.TrimSpace(task.Report)
	}

	project := knowledgeResolveProject(task.Project, a.Project, st.Project)
	ts := now()

	refs := knowledgeCollectEvidenceRefs(task, rawReport)
	goal := knowledgeBuildGoal(task)
	summary := knowledgeBuildSummary(rawReport, a.Summary)
	provenance := knowledgeBuildProvenance(a, task)

	if (rawReport != "" || strings.TrimSpace(a.Summary) != "" || len(refs) > 0) &&
		(goal != "" || summary != "" || len(refs) > 0) {
		episodeText := knowledgeFormatEpisode(goal, summary, refs, provenance)
		if episodeText != "" && !knowledgeContainsSecret(episodeText) {
			knowledgeUpsertMemory(st, Memory{
				Kind:    knowledgeKindEpisode,
				Project: project,
				AgentID: strings.TrimSpace(a.ID),
				TaskID:  strings.TrimSpace(task.ID),
				Text:    episodeText,
				At:      ts,
			})
		}
	}

	if rawReport == "" {
		return
	}
	items := knowledgeExtractExplicitItems(rawReport)
	for _, item := range items {
		text := knowledgeOneLine(item.text, knowledgeMaxItemRunes)
		if text == "" || knowledgeIsPlaceholder(text) || knowledgeContainsSecret(text) {
			continue
		}
		knowledgeUpsertMemory(st, Memory{
			Kind:    item.kind,
			Project: project,
			AgentID: strings.TrimSpace(a.ID),
			TaskID:  strings.TrimSpace(task.ID),
			Text:    text,
			At:      ts,
		})
	}
}

// lookupHistory searches published memories, board evidence, and historical
// handoffs (never raw Agent.History or Agent.Transcript). When project is
// non-empty, results are scoped to that project (plus global memories); when
// project is empty, all projects are searched.
func lookupHistory(st *State, query, project string, limit int) string {
	if st == nil {
		return ""
	}
	scopeProject := knowledgeNormalizeProject(project)
	if limit <= 0 {
		limit = knowledgeDefaultLookupLimit
	}
	if limit > knowledgeMaxLookupLimit {
		limit = knowledgeMaxLookupLimit
	}

	q := strings.ToLower(strings.TrimSpace(query))
	tokens := knowledgeQueryTokens(q)

	records := knowledgeCollectRecords(st, scopeProject)
	if len(records) == 0 {
		return ""
	}

	var matched []knowledgeRecord
	for _, rec := range records {
		score := knowledgeScoreRecord(rec, q, tokens)
		if score <= 0 {
			continue
		}
		rec.score = score
		matched = append(matched, rec)
	}
	if len(matched) == 0 {
		return ""
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		if matched[i].at != matched[j].at {
			return matched[i].at > matched[j].at
		}
		pi := knowledgeSourceRank(matched[i].source)
		pj := knowledgeSourceRank(matched[j].source)
		if pi != pj {
			return pi < pj
		}
		if matched[i].taskID != matched[j].taskID {
			return matched[i].taskID < matched[j].taskID
		}
		if matched[i].id != matched[j].id {
			return matched[i].id < matched[j].id
		}
		return matched[i].text < matched[j].text
	})

	deduped := make([]knowledgeRecord, 0, min(len(matched), limit))
	seen := make(map[string]struct{}, len(matched))
	for _, rec := range matched {
		key := rec.project + "\x00" + knowledgeNormalizeContent(rec.text)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, rec)
		if len(deduped) >= limit {
			break
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "History Results (%d):\n", len(deduped))
	for _, rec := range deduped {
		b.WriteString(knowledgeFormatRecord(rec, tokens))
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func knowledgeCollectRecords(st *State, scopeProject string) []knowledgeRecord {
	var out []knowledgeRecord

	// 1. Durable knowledge base (memories published via memory_publish and captured episodes/items).
	for _, m := range st.Knowledge {
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		mProj := knowledgeNormalizeProject(m.Project)
		if scopeProject != "" && mProj != "" && !knowledgeSameProject(mProj, scopeProject) {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(m.Kind))
		if kind == "" {
			kind = knowledgeKindFact
		}
		out = append(out, knowledgeRecord{
			source:     "memory",
			kind:       kind,
			project:    mProj,
			taskID:     strings.TrimSpace(m.TaskID),
			agentID:    strings.TrimSpace(m.AgentID),
			text:       text,
			at:         m.At,
			id:         m.ID,
			searchText: strings.ToLower(kind + " " + mProj + " " + m.TaskID + " " + m.AgentID + " " + text),
			exactProj:  scopeProject != "" && mProj != "" && knowledgeSameProject(mProj, scopeProject),
		})
	}

	// Build timestamp lookup for handoff envelopes by (taskID, from).
	handoffEnvTime := make(map[string]int64)
	for _, env := range st.Messages {
		if !strings.EqualFold(strings.TrimSpace(env.Kind), "handoff") {
			continue
		}
		k := strings.TrimSpace(env.TaskID) + "\x00" + strings.TrimSpace(env.From)
		if env.At > handoffEnvTime[k] {
			handoffEnvTime[k] = env.At
		}
	}

	// 2. Published board evidence and task handoffs.
	taskIDs := make([]string, 0, len(st.Tasks))
	for id := range st.Tasks {
		taskIDs = append(taskIDs, id)
	}
	sort.Strings(taskIDs)

	seenHandoffPair := make(map[string]struct{})
	for _, tid := range taskIDs {
		t := st.Tasks[tid]
		if t == nil {
			continue
		}
		var ownerProj string
		if t.Owner != "" && st.Agents != nil {
			if owner := st.Agents[t.Owner]; owner != nil {
				ownerProj = owner.Project
			}
		}
		taskProj := knowledgeResolveProject(t.Project, ownerProj, st.Project)
		if scopeProject != "" && !knowledgeSameProject(taskProj, scopeProject) {
			continue
		}
		exactProj := scopeProject != "" && knowledgeSameProject(taskProj, scopeProject)

		for _, ent := range t.Board {
			entText := strings.TrimSpace(ent.Text)
			entRef := strings.TrimSpace(ent.Ref)
			if entText == "" && entRef == "" {
				continue
			}
			displayText := entText
			if displayText == "" {
				displayText = entRef
			}
			kind := strings.ToLower(strings.TrimSpace(ent.Kind))
			if kind == "" {
				kind = "evidence"
			}
			out = append(out, knowledgeRecord{
				source:     "evidence",
				kind:       kind,
				project:    taskProj,
				taskID:     t.ID,
				taskTitle:  strings.TrimSpace(t.Title),
				agentID:    strings.TrimSpace(ent.Author),
				ref:        entRef,
				text:       displayText,
				at:         ent.At,
				id:         ent.ID,
				searchText: strings.ToLower(kind + " " + entRef + " " + t.ID + " " + t.Title + " " + taskProj + " " + ent.Author + " " + displayText),
				exactProj:  exactProj,
			})
		}

		seenTaskReport := make(map[string]struct{})
		if len(t.Handoffs) > 0 {
			agentIDs := make([]string, 0, len(t.Handoffs))
			for aid := range t.Handoffs {
				agentIDs = append(agentIDs, aid)
			}
			sort.Strings(agentIDs)
			for _, aid := range agentIDs {
				body := strings.TrimSpace(t.Handoffs[aid])
				if body == "" {
					continue
				}
				pairKey := t.ID + "\x00" + strings.TrimSpace(aid)
				seenHandoffPair[pairKey] = struct{}{}
				seenTaskReport[knowledgeNormalizeContent(body)] = struct{}{}

				ts := handoffEnvTime[pairKey]
				if ts == 0 && st.Agents != nil {
					if ag := st.Agents[aid]; ag != nil {
						ts = ag.Updated
					}
				}
				if ts == 0 {
					ts = t.Started
				}
				out = append(out, knowledgeRecord{
					source:     "handoff",
					kind:       "handoff",
					project:    taskProj,
					taskID:     t.ID,
					taskTitle:  strings.TrimSpace(t.Title),
					agentID:    strings.TrimSpace(aid),
					text:       body,
					at:         ts,
					id:         t.ID + ":" + aid,
					searchText: strings.ToLower("handoff " + t.ID + " " + t.Title + " " + t.Criteria + " " + taskProj + " " + aid + " " + body),
					exactProj:  exactProj,
				})
			}
		}

		if rep := strings.TrimSpace(t.Report); rep != "" {
			if _, exists := seenTaskReport[knowledgeNormalizeContent(rep)]; !exists {
				owner := strings.TrimSpace(t.Owner)
				if owner != "" {
					seenHandoffPair[t.ID+"\x00"+owner] = struct{}{}
				}
				ts := t.Started
				if owner != "" && st.Agents != nil {
					if ag := st.Agents[owner]; ag != nil && ag.Updated > ts {
						ts = ag.Updated
					}
				}
				out = append(out, knowledgeRecord{
					source:     "handoff",
					kind:       "handoff",
					project:    taskProj,
					taskID:     t.ID,
					taskTitle:  strings.TrimSpace(t.Title),
					agentID:    owner,
					text:       rep,
					at:         ts,
					id:         t.ID + ":report",
					searchText: strings.ToLower("handoff " + t.ID + " " + t.Title + " " + t.Criteria + " " + taskProj + " " + owner + " " + rep),
					exactProj:  exactProj,
				})
			}
		}
	}

	// 3. Standalone handoff envelopes in st.Messages not already covered by Task.Handoffs.
	for _, env := range st.Messages {
		if !strings.EqualFold(strings.TrimSpace(env.Kind), "handoff") {
			continue
		}
		body := strings.TrimSpace(env.Text)
		if body == "" {
			continue
		}
		tid := strings.TrimSpace(env.TaskID)
		from := strings.TrimSpace(env.From)
		if tid != "" {
			if _, covered := seenHandoffPair[tid+"\x00"+from]; covered {
				continue
			}
		}
		var taskProj, taskTitle, fromProj, toProj string
		if tid != "" && st.Tasks != nil {
			if t := st.Tasks[tid]; t != nil {
				taskProj = t.Project
				taskTitle = strings.TrimSpace(t.Title)
			}
		}
		if st.Agents != nil {
			if ag := st.Agents[from]; ag != nil {
				fromProj = ag.Project
			}
			if ag := st.Agents[strings.TrimSpace(env.To)]; ag != nil {
				toProj = ag.Project
			}
		}
		envProj := knowledgeResolveProject(taskProj, fromProj, toProj)
		if scopeProject != "" && !knowledgeSameProject(envProj, scopeProject) {
			continue
		}
		out = append(out, knowledgeRecord{
			source:     "handoff",
			kind:       "handoff",
			project:    envProj,
			taskID:     tid,
			taskTitle:  taskTitle,
			agentID:    from,
			text:       body,
			at:         env.At,
			id:         env.ID,
			searchText: strings.ToLower("handoff " + tid + " " + taskTitle + " " + envProj + " " + from + " " + body),
			exactProj:  scopeProject != "" && knowledgeSameProject(envProj, scopeProject),
		})
	}

	return out
}

func knowledgeScoreRecord(rec knowledgeRecord, query string, tokens []string) int {
	if len(tokens) == 0 {
		if rec.exactProj {
			return 2
		}
		return 1
	}
	score := 0
	if query != "" && strings.Contains(rec.searchText, query) {
		score += 6
	}
	for _, tok := range tokens {
		if strings.Contains(rec.searchText, tok) {
			score += 3
		}
		if strings.EqualFold(rec.kind, tok) || strings.EqualFold(rec.ref, tok) || strings.EqualFold(rec.taskID, tok) {
			score++
		}
	}
	if score == 0 {
		return 0
	}
	if rec.exactProj {
		score++
	}
	return score
}

func knowledgeSourceRank(source string) int {
	switch source {
	case "memory":
		return 0
	case "evidence":
		return 1
	default:
		return 2
	}
}

func knowledgeFormatRecord(rec knowledgeRecord, tokens []string) string {
	scope := "global"
	if rec.project != "" {
		scope = "project:" + rec.project
	}

	var meta []string
	switch rec.source {
	case "memory":
		meta = append(meta, "memory:"+rec.kind)
	case "evidence":
		meta = append(meta, "evidence:"+rec.kind)
	default:
		meta = append(meta, "handoff")
	}
	meta = append(meta, scope)
	if rec.taskID != "" {
		if rec.source == "handoff" && rec.taskTitle != "" {
			meta = append(meta, fmt.Sprintf("task=%s (%s)", rec.taskID, knowledgeOneLine(rec.taskTitle, 48)))
		} else {
			meta = append(meta, "task="+rec.taskID)
		}
	}
	if rec.ref != "" {
		meta = append(meta, "ref="+rec.ref)
	}
	if rec.agentID != "" {
		meta = append(meta, "by "+rec.agentID)
	}

	snippet := knowledgeExcerpt(rec.text, tokens, knowledgeMaxLookupSnippet)
	return fmt.Sprintf("- [%s] %s", strings.Join(meta, " | "), snippet)
}

func knowledgeUpsertMemory(st *State, cand Memory) {
	cand.Text = strings.TrimSpace(cand.Text)
	if cand.Text == "" || knowledgeContainsSecret(cand.Text) {
		return
	}
	cand.Kind = strings.ToLower(strings.TrimSpace(cand.Kind))
	if cand.Kind == "" {
		cand.Kind = knowledgeKindFact
	}
	cand.Project = knowledgeNormalizeProject(cand.Project)
	if cand.At == 0 {
		cand.At = now()
	}

	candNorm := knowledgeNormalizeContent(cand.Text)
	for i := range st.Knowledge {
		m := &st.Knowledge[i]
		if !knowledgeSameProject(m.Project, cand.Project) {
			continue
		}
		if knowledgeNormalizeContent(m.Text) == candNorm {
			if cand.At > m.At {
				m.At = cand.At
			}
			return
		}
		if cand.Kind == knowledgeKindEpisode && cand.TaskID != "" &&
			strings.EqualFold(m.Kind, knowledgeKindEpisode) && strings.TrimSpace(m.TaskID) == cand.TaskID {
			m.Text = cand.Text
			m.AgentID = cand.AgentID
			if cand.At > m.At {
				m.At = cand.At
			}
			return
		}
	}

	if cand.ID == "" {
		cand.ID = newID()
	}
	st.Knowledge = append(st.Knowledge, cand)
}

func knowledgeBuildGoal(task *Task) string {
	goal := knowledgeOneLine(task.Title, knowledgeMaxGoalRunes)
	if goal == "" {
		goal = knowledgeOneLine(task.Criteria, knowledgeMaxGoalRunes)
	}
	if knowledgeContainsSecret(goal) {
		return ""
	}
	return goal
}

func knowledgeCollectEvidenceRefs(task *Task, report string) []string {
	var refs []string
	seen := make(map[string]struct{})
	addRef := func(ref string) {
		ref = knowledgeOneLine(ref, 96)
		if ref == "" || knowledgeIsPlaceholder(ref) || knowledgeContainsSecret(ref) {
			return
		}
		key := strings.ToLower(ref)
		if _, ok := seen[key]; ok {
			return
		}
		if len(refs) >= knowledgeMaxEvidenceRefs {
			return
		}
		seen[key] = struct{}{}
		refs = append(refs, ref)
	}

	for _, ent := range task.Board {
		if ref := strings.TrimSpace(ent.Ref); ref != "" {
			addRef(ref)
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(ent.Kind))
		if ent.ID != "" && (kind == "evidence" || kind == "test_result" || kind == "artifact") {
			addRef(kind + ":" + strings.TrimSpace(ent.ID))
		}
	}

	if report != "" && len(refs) < knowledgeMaxEvidenceRefs {
		inFence := false
		for _, rawLine := range strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(rawLine)
			if strings.HasPrefix(trimmed, "```") {
				inFence = !inFence
				continue
			}
			if inFence || trimmed == "" {
				continue
			}
			if val, ok := knowledgeParseEvidenceLine(trimmed); ok {
				for _, part := range strings.FieldsFunc(val, func(r rune) bool { return r == ',' || r == ';' }) {
					addRef(part)
				}
			}
		}
	}

	return refs
}

func knowledgeBuildSummary(report, fallbackSummary string) string {
	if report != "" {
		var explicitLines []string
		var fallbackLines []string
		inFence := false
		section := ""
		for _, rawLine := range strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n") {
			trimmed := strings.TrimSpace(rawLine)
			if strings.HasPrefix(trimmed, "```") {
				inFence = !inFence
				continue
			}
			if inFence {
				continue
			}
			if trimmed == "" {
				if section != "" && section != "summary" {
					section = ""
				}
				continue
			}
			if knowledgeIsDivider(trimmed) {
				section = ""
				continue
			}

			if kind, inline, ok := knowledgeParseExplicitMarker(trimmed); ok {
				if inline == "" {
					section = kind
				} else {
					section = ""
				}
				continue
			}
			if _, ok := knowledgeParseEvidenceLine(trimmed); ok {
				section = ""
				continue
			}

			if label, rest, isHeader := knowledgeParseSectionOrSummaryLine(trimmed); isHeader {
				if label == "summary" {
					section = "summary"
					if rest != "" && !knowledgeContainsSecret(rest) {
						explicitLines = append(explicitLines, rest)
					}
				} else {
					section = label
				}
				continue
			}

			if section != "" && section != "summary" {
				// Skip lines belonging to explicit knowledge sections or other non-summary headings when collecting fallback.
				if section == knowledgeKindFact || section == knowledgeKindRecipe || section == knowledgeKindFailedApproach {
					continue
				}
			}

			cleanLine := knowledgeStripListPrefix(trimmed)
			if cleanLine == "" || knowledgeContainsSecret(cleanLine) {
				continue
			}
			if section == "summary" {
				if len(explicitLines) < 3 {
					explicitLines = append(explicitLines, cleanLine)
				}
			} else if len(fallbackLines) < 3 {
				fallbackLines = append(fallbackLines, cleanLine)
			}
		}

		chosen := explicitLines
		if len(chosen) == 0 {
			chosen = fallbackLines
		}
		if len(chosen) > 0 {
			s := knowledgeOneLine(strings.Join(chosen, " "), knowledgeMaxSummaryRunes)
			if s != "" && !knowledgeContainsSecret(s) {
				return s
			}
		}
	}

	if strings.TrimSpace(fallbackSummary) != "" {
		var safe []string
		for _, ln := range strings.Split(strings.ReplaceAll(fallbackSummary, "\r\n", "\n"), "\n") {
			t := strings.TrimSpace(ln)
			if t == "" || knowledgeContainsSecret(t) {
				continue
			}
			safe = append(safe, t)
		}
		s := knowledgeOneLine(strings.Join(safe, " "), knowledgeMaxSummaryRunes)
		if s != "" && !knowledgeContainsSecret(s) {
			return s
		}
	}
	return ""
}

func knowledgeBuildProvenance(a *Agent, task *Task) string {
	var parts []string
	if tid := strings.TrimSpace(task.ID); tid != "" && !knowledgeContainsSecret(tid) {
		parts = append(parts, "task="+tid)
	}
	aid := strings.TrimSpace(a.ID)
	name := strings.TrimSpace(a.Name)
	seniorLabel := aid
	if name != "" && name != aid {
		seniorLabel = name + "(" + aid + ")"
	}
	if seniorLabel != "" && !knowledgeContainsSecret(seniorLabel) {
		parts = append(parts, "senior="+seniorLabel)
	}

	if len(task.Handoffs) > 0 {
		var contribs []string
		for mid := range task.Handoffs {
			mid = strings.TrimSpace(mid)
			if mid == "" || mid == aid || knowledgeContainsSecret(mid) {
				continue
			}
			contribs = append(contribs, mid)
		}
		sort.Strings(contribs)
		if len(contribs) > 0 {
			parts = append(parts, "contributors="+strings.Join(contribs, ","))
		}
	}
	if host := strings.TrimSpace(a.Host); host != "" && !knowledgeContainsSecret(host) {
		parts = append(parts, "host="+host)
	}
	if branch := strings.TrimSpace(a.Branch); branch != "" && !knowledgeContainsSecret(branch) {
		parts = append(parts, "branch="+branch)
	}
	return strings.Join(parts, " ")
}

func knowledgeFormatEpisode(goal, summary string, refs []string, provenance string) string {
	var parts []string
	if goal != "" {
		parts = append(parts, "Goal: "+goal)
	}
	if summary != "" {
		parts = append(parts, "Summary: "+summary)
	}
	if len(refs) > 0 {
		parts = append(parts, "Evidence: "+strings.Join(refs, ", "))
	}
	if provenance != "" {
		parts = append(parts, "Provenance: "+provenance)
	}
	return strings.Join(parts, " | ")
}

// knowledgeExtractExplicitItems extracts reusable facts, recipes, and failed
// approaches ONLY when explicitly marked via section headers or anchored
// inline prefixes outside fenced code blocks.
func knowledgeExtractExplicitItems(report string) []knowledgeExtractedItem {
	var items []knowledgeExtractedItem
	inFence := false
	activeKind := ""
	sawBlankAfterSection := false

	addItem := func(kind, text string) {
		if len(items) >= knowledgeMaxExtractedItems {
			return
		}
		cleaned := strings.TrimSpace(text)
		if cleaned == "" || knowledgeIsPlaceholder(cleaned) {
			return
		}
		items = append(items, knowledgeExtractedItem{kind: kind, text: cleaned})
	}

	for _, rawLine := range strings.Split(strings.ReplaceAll(report, "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if trimmed == "" {
			if activeKind != "" {
				sawBlankAfterSection = true
			}
			continue
		}
		if knowledgeIsDivider(trimmed) {
			activeKind = ""
			sawBlankAfterSection = false
			continue
		}

		if kind, inline, ok := knowledgeParseExplicitMarker(trimmed); ok {
			if inline != "" {
				addItem(kind, inline)
				activeKind = ""
				sawBlankAfterSection = false
			} else {
				activeKind = kind
				sawBlankAfterSection = false
			}
			continue
		}

		// Any other markdown heading or explicit section header closes the active section.
		if knowledgeIsGenericHeading(trimmed) {
			activeKind = ""
			sawBlankAfterSection = false
			continue
		}

		if activeKind == "" {
			continue
		}

		isBullet := knowledgeHasListPrefix(trimmed)
		if sawBlankAfterSection && !isBullet {
			activeKind = ""
			sawBlankAfterSection = false
			continue
		}
		sawBlankAfterSection = false
		addItem(activeKind, knowledgeStripListPrefix(trimmed))
	}

	return items
}

func knowledgeParseExplicitMarker(line string) (kind string, inline string, ok bool) {
	s := strings.TrimSpace(line)
	s = knowledgeStripListPrefix(s)
	s = strings.TrimLeft(s, "#")
	s = strings.TrimSpace(s)

	// Bracketed inline prefix: [FACT] ..., [RECIPE] ..., [FAILED APPROACH] ...
	if strings.HasPrefix(s, "[") {
		if end := strings.IndexByte(s, ']'); end > 1 {
			tag := knowledgeNormalizeMarkerLabel(s[1:end])
			if k := knowledgeMapMarkerKind(tag); k != "" {
				rest := strings.TrimSpace(s[end+1:])
				rest = strings.TrimLeft(rest, ":- ")
				return k, strings.TrimSpace(rest), true
			}
		}
	}

	// Heading or colon-prefixed line (allowing **bold** wrapping on the label).
	unbold := strings.ReplaceAll(s, "**", "")
	unbold = strings.ReplaceAll(unbold, "__", "")
	unbold = strings.TrimSpace(unbold)

	if idx := strings.IndexByte(unbold, ':'); idx > 0 {
		label := knowledgeNormalizeMarkerLabel(unbold[:idx])
		if k := knowledgeMapMarkerKind(label); k != "" {
			rest := strings.TrimSpace(unbold[idx+1:])
			return k, rest, true
		}
	}

	// Bare markdown heading without trailing colon (e.g., "## Reusable Facts").
	if strings.HasPrefix(strings.TrimSpace(line), "#") ||
		(strings.HasPrefix(strings.TrimSpace(line), "**") && strings.HasSuffix(strings.TrimSpace(line), "**")) {
		label := knowledgeNormalizeMarkerLabel(unbold)
		if k := knowledgeMapMarkerKind(label); k != "" {
			return k, "", true
		}
	}

	return "", "", false
}

func knowledgeParseEvidenceLine(line string) (string, bool) {
	s := strings.TrimSpace(line)
	s = knowledgeStripListPrefix(s)
	unbold := strings.ReplaceAll(strings.ReplaceAll(s, "**", ""), "__", "")
	unbold = strings.TrimSpace(unbold)

	if strings.HasPrefix(unbold, "[") {
		if end := strings.IndexByte(unbold, ']'); end > 1 {
			tag := knowledgeNormalizeMarkerLabel(unbold[1:end])
			if tag == "evidence" || tag == "evidence ref" || tag == "evidence refs" {
				return strings.TrimSpace(strings.TrimLeft(unbold[end+1:], ":- ")), true
			}
		}
	}
	if idx := strings.IndexByte(unbold, ':'); idx > 0 {
		label := knowledgeNormalizeMarkerLabel(unbold[:idx])
		if label == "evidence" || label == "evidence ref" || label == "evidence refs" || label == "artifact refs" {
			return strings.TrimSpace(unbold[idx+1:]), true
		}
	}
	return "", false
}

func knowledgeParseSectionOrSummaryLine(line string) (label string, rest string, isHeader bool) {
	trimmed := strings.TrimSpace(line)
	unbold := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(trimmed, "**", ""), "__", ""))
	if strings.HasPrefix(trimmed, "#") {
		h := knowledgeNormalizeMarkerLabel(strings.TrimLeft(unbold, "#"))
		if h == "summary" || h == "outcome" || h == "result" || h == "overview" {
			return "summary", "", true
		}
		return "other", "", true
	}
	if idx := strings.IndexByte(unbold, ':'); idx > 0 && idx <= 28 {
		lbl := knowledgeNormalizeMarkerLabel(unbold[:idx])
		if lbl == "summary" || lbl == "outcome" || lbl == "result" {
			return "summary", strings.TrimSpace(unbold[idx+1:]), true
		}
		if strings.TrimSpace(unbold[idx+1:]) == "" && !knowledgeHasListPrefix(trimmed) {
			return "other", "", true
		}
	}
	return "", "", false
}

func knowledgeIsGenericHeading(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "#") {
		return true
	}
	if knowledgeHasListPrefix(trimmed) {
		return false
	}
	unbold := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(trimmed, "**", ""), "__", ""))
	if strings.HasSuffix(unbold, ":") && len(unbold) <= 40 && !strings.ContainsAny(unbold[:len(unbold)-1], ".,;!?") {
		return true
	}
	return false
}

func knowledgeNormalizeMarkerLabel(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.TrimRight(s, ":")
	return strings.Join(strings.Fields(s), " ")
}

func knowledgeMapMarkerKind(label string) string {
	switch label {
	case "fact", "facts", "reusable fact", "reusable facts", "key fact", "key facts":
		return knowledgeKindFact
	case "recipe", "recipes", "reusable recipe", "reusable recipes", "runbook", "playbook":
		return knowledgeKindRecipe
	case "failed approach", "failed approaches", "dead end", "dead ends", "pitfall", "pitfalls", "what did not work", "what didn't work":
		return knowledgeKindFailedApproach
	default:
		return ""
	}
}

func knowledgeHasListPrefix(line string) bool {
	s := strings.TrimSpace(line)
	if strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "* ") || strings.HasPrefix(s, "• ") {
		return true
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(s) && (s[i] == '.' || s[i] == ')') && s[i+1] == ' ' {
		return true
	}
	return false
}

func knowledgeStripListPrefix(line string) string {
	s := strings.TrimSpace(line)
	for _, pfx := range []string{"- ", "* ", "• "} {
		if strings.HasPrefix(s, pfx) {
			return strings.TrimSpace(s[len(pfx):])
		}
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i > 0 && i+1 < len(s) && (s[i] == '.' || s[i] == ')') && s[i+1] == ' ' {
		return strings.TrimSpace(s[i+2:])
	}
	return s
}

func knowledgeIsDivider(line string) bool {
	s := strings.TrimSpace(line)
	return s == "---" || s == "***" || s == "___"
}

func knowledgeIsPlaceholder(s string) bool {
	norm := strings.ToLower(strings.Trim(strings.TrimSpace(s), "()[]<>.\"'`"))
	switch norm {
	case "", "none", "n/a", "na", "nil", "null", "nothing", "-", "tbd", "todo":
		return true
	default:
		return false
	}
}

func knowledgeContainsSecret(s string) bool {
	if strings.TrimSpace(s) == "" {
		return false
	}
	if knowledgeSecretTokenRe.MatchString(s) {
		return true
	}
	for _, m := range knowledgeSecretAuthRe.FindAllStringSubmatch(s, -1) {
		if len(m) >= 2 && !knowledgeIsBenignSecretValue(m[1], false) {
			return true
		}
	}
	for _, m := range knowledgeSecretURLRe.FindAllStringSubmatch(s, -1) {
		if len(m) >= 2 && !knowledgeIsBenignSecretValue(m[1], false) {
			return true
		}
	}
	for _, m := range knowledgeSecretKVRe.FindAllStringSubmatch(s, -1) {
		if len(m) < 4 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(m[1]))
		delim := m[2]
		val := strings.TrimSpace(m[3])
		allowNum := key == "token"
		if knowledgeIsBenignSecretValue(val, allowNum) {
			continue
		}
		// Bare "token: <word>" in prose requires token-like shape to avoid false positives.
		if key == "token" && delim == ":" && !knowledgeLooksLikeSecretLiteral(val) {
			continue
		}
		return true
	}
	return false
}

func knowledgeIsBenignSecretValue(val string, allowShortNumber bool) bool {
	v := strings.Trim(strings.TrimSpace(val), `"'`+"`")
	if len(v) < 6 {
		return true
	}
	if strings.HasPrefix(v, "$") || (strings.HasPrefix(v, "<") && strings.HasSuffix(v, ">")) ||
		(strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}")) {
		return true
	}
	lower := strings.ToLower(v)
	for _, marker := range []string{
		"redacted", "placeholder", "example", "changeme", "your_", "your-",
		"dummy", "sample", "replace_me", "replace-me", "unset", "empty",
		"optional", "required", "missing", "expired", "invalid", "refreshed",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// All repeated characters such as "********" or "xxxxxxxx".
	allSame := true
	first := rune(0)
	for i, r := range v {
		if i == 0 {
			first = r
			continue
		}
		if r != first {
			allSame = false
			break
		}
	}
	if allSame {
		return true
	}
	if allowShortNumber && len(v) < 16 {
		allDigits := true
		for _, r := range v {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return true
		}
	}
	return false
}

func knowledgeLooksLikeSecretLiteral(val string) bool {
	v := strings.Trim(strings.TrimSpace(val), `"'`+"`")
	if len(v) < 12 {
		return false
	}
	var hasDigit, hasUpper, hasLower, hasSym bool
	for _, r := range v {
		switch {
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case r == '_' || r == '-' || r == '.' || r == '+' || r == '/' || r == '=':
			hasSym = true
		}
	}
	classes := 0
	if hasDigit {
		classes++
	}
	if hasUpper {
		classes++
	}
	if hasLower {
		classes++
	}
	if hasSym {
		classes++
	}
	return classes >= 2
}

func knowledgeResolveProject(candidates ...string) string {
	for _, c := range candidates {
		if norm := knowledgeNormalizeProject(c); norm != "" {
			return norm
		}
	}
	return ""
}

func knowledgeNormalizeProject(project string) string {
	p := strings.TrimSpace(project)
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return p
}

func knowledgeSameProject(a, b string) bool {
	na := knowledgeNormalizeProject(a)
	nb := knowledgeNormalizeProject(b)
	return na == nb
}

func knowledgeNormalizeContent(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), " "))
}

func knowledgeQueryTokens(q string) []string {
	if q == "" {
		return nil
	}
	fields := strings.Fields(q)
	out := make([]string, 0, len(fields))
	seen := make(map[string]struct{}, len(fields))
	for _, f := range fields {
		tok := strings.Trim(f, ",;:.!?()[]\"'`")
		if tok == "" {
			continue
		}
		if _, ok := seen[tok]; ok {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

func knowledgeOneLine(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func knowledgeExcerpt(text string, tokens []string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	runes := []rune(collapsed)
	if maxRunes <= 0 || len(runes) <= maxRunes {
		return collapsed
	}
	if len(tokens) == 0 {
		return knowledgeOneLine(collapsed, maxRunes)
	}

	lower := strings.ToLower(collapsed)
	bestByte := -1
	for _, tok := range tokens {
		if idx := strings.Index(lower, tok); idx >= 0 && (bestByte < 0 || idx < bestByte) {
			bestByte = idx
		}
	}
	if bestByte < 0 {
		return knowledgeOneLine(collapsed, maxRunes)
	}

	matchRune := len([]rune(collapsed[:bestByte]))
	if matchRune < maxRunes/2 {
		return knowledgeOneLine(collapsed, maxRunes)
	}

	start := matchRune - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes - 6
	if end > len(runes) {
		end = len(runes)
		start = max(0, end-(maxRunes-6))
	}
	prefix := ""
	suffix := ""
	if start > 0 {
		prefix = "..."
	}
	if end < len(runes) {
		suffix = "..."
	}
	return prefix + strings.TrimSpace(string(runes[start:end])) + suffix
}
