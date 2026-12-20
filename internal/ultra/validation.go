package ultra

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const (
	validationKindBuild   = "build"
	validationKindPass    = "pass"
	validationKindFail    = "fail"
	validationKindBlocker = "blocker"
)

// validationFieldPattern matches labeled "config" (or "configuration") and
// "evidence" markers in pass/fail entry text (supports :, =, " - ", and bold).
var validationFieldPattern = regexp.MustCompile(`(?i)(?:^|[\s,;|(\[-])\*{0,2}(config(?:uration)?|evidence)\*{0,2}\s*(?:[:=]|\s-\s)\s*\*{0,2}`)

type buildValidationState struct {
	base     string
	ref      string
	version  int
	buildIdx int
	outcome  string // "", "pass", "fail", "blocked"
}

// pendingValidations returns actionable short strings for the latest versioned
// kind=build artifact refs on task.Board that still require explicit testing.
// Generic standalone entries (e.g. kind=artifact) do not opt into validation.
// Legitimate blockers (kind=blocker after the latest build, or blocked/cancelled
// task status) prevent an endless loop without marking the build as passed.
func pendingValidations(task *Task) []string {
	if task == nil {
		return nil
	}
	status := strings.ToLower(strings.TrimSpace(task.Status))
	if status == "blocked" || status == "cancelled" {
		return nil
	}

	states := collectBuildValidationStates(task.Board)
	if len(states) == 0 {
		return nil
	}

	var pending []*buildValidationState
	for _, st := range states {
		if st.outcome == validationKindPass || st.outcome == "blocked" {
			continue
		}
		pending = append(pending, st)
	}
	if len(pending) == 0 {
		return nil
	}

	sort.Slice(pending, func(i, j int) bool {
		if pending[i].buildIdx != pending[j].buildIdx {
			return pending[i].buildIdx < pending[j].buildIdx
		}
		return pending[i].ref < pending[j].ref
	})

	out := make([]string, 0, len(pending))
	for _, st := range pending {
		if st.outcome == validationKindFail {
			out = append(out, fmt.Sprintf("%s: failed validation — publish a new build and kind=pass, re-validate ref=%s with kind=pass, or kind=blocker if blocked", st.ref, st.ref))
			continue
		}
		out = append(out, fmt.Sprintf("%s: untested build — publish kind=pass or kind=fail with ref=%s (include config and evidence), or kind=blocker if blocked", st.ref, st.ref))
	}
	return out
}

// checkValidation validates a candidate board entry before it is appended to
// task.Board. Non-validation kinds (including standalone kind=artifact) return
// nil to preserve existing board compatibility.
func checkValidation(task *Task, entry Entry) error {
	kind := strings.ToLower(strings.TrimSpace(entry.Kind))
	switch kind {
	case validationKindBuild:
		return checkBuildEntry(task, entry)
	case validationKindPass, validationKindFail:
		return checkValidationEventEntry(task, kind, entry)
	case validationKindBlocker:
		if strings.TrimSpace(entry.Text) == "" {
			return errors.New("blocker entry requires non-empty reason text")
		}
		return nil
	default:
		return nil
	}
}

func checkBuildEntry(task *Task, entry Entry) error {
	if strings.TrimSpace(entry.Text) == "" {
		return errors.New("build entry requires non-empty text describing the artifact")
	}
	var board []Entry
	if task != nil {
		board = task.Board
	}
	ref := strings.TrimSpace(entry.Ref)
	if ref == "" {
		return fmt.Errorf("build entry requires a versioned ref (e.g. %s)", collabVersionArtifactRef(board, validationKindBuild))
	}
	base, ver, hasVer := collabSplitVersionRef(ref)
	base = strings.TrimSpace(base)
	if !hasVer || ver <= 0 || base == "" {
		return fmt.Errorf("build ref %q must be versioned (e.g. %s)", ref, collabVersionArtifactRef(board, ref))
	}
	if task == nil {
		return nil
	}
	latest := latestBuildEntries(board)
	if cur, ok := latest[strings.ToLower(base)]; ok && ver <= cur.version {
		return fmt.Errorf("build ref %q must be newer than existing build %s (next: %s)",
			ref, cur.ref, collabVersionArtifactRef(board, base))
	}
	return nil
}

func checkValidationEventEntry(task *Task, kind string, entry Entry) error {
	if task == nil {
		return fmt.Errorf("validation %s requires an active task with a published kind=build ref", kind)
	}
	ref := strings.TrimSpace(entry.Ref)
	if ref == "" {
		return fmt.Errorf("validation %s requires an exact versioned build ref (e.g. %s)", kind, collabVersionArtifactRef(nil, validationKindBuild))
	}
	base, ver, hasVer := collabSplitVersionRef(ref)
	base = strings.TrimSpace(base)
	if !hasVer || ver <= 0 || base == "" {
		return fmt.Errorf("validation %s ref %q must be an exact versioned build ref (e.g. %s)", kind, ref, collabVersionArtifactRef(task.Board, ref))
	}

	latest := latestBuildEntries(task.Board)
	cur, ok := latest[strings.ToLower(base)]
	if !ok {
		return fmt.Errorf("validation %s ref %q does not match any published kind=build artifact", kind, ref)
	}
	if cur.ref != ref {
		if ver < cur.version {
			return fmt.Errorf("validation %s ref %q is superseded by latest build %s; validate %s instead", kind, ref, cur.ref, cur.ref)
		}
		return fmt.Errorf("validation %s ref %q does not match exact latest build ref %s", kind, ref, cur.ref)
	}

	return checkValidationEvidenceText(kind, ref, entry.Text)
}

func checkValidationEvidenceText(kind, ref, text string) error {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return fmt.Errorf("validation %s for %s requires config and evidence in text (e.g. \"config: <env/flags>; evidence: <observed result>\")", kind, ref)
	}

	matches := validationFieldPattern.FindAllStringSubmatchIndex(trimmed, -1)
	firstConfig := -1
	firstEvidence := -1
	for i, m := range matches {
		field := strings.ToLower(trimmed[m[2]:m[3]])
		if strings.HasPrefix(field, "config") {
			if firstConfig == -1 {
				firstConfig = i
			}
		} else if field == "evidence" {
			if firstEvidence == -1 {
				firstEvidence = i
			}
		}
	}

	var configVal, evidenceVal string
	if firstConfig != -1 {
		end := len(trimmed)
		if firstEvidence != -1 && matches[firstEvidence][0] >= matches[firstConfig][1] {
			end = matches[firstEvidence][0]
		}
		configVal = cleanValidationFieldValue(trimmed[matches[firstConfig][1]:end])
	}
	if firstEvidence != -1 {
		end := len(trimmed)
		if firstConfig != -1 && matches[firstConfig][0] >= matches[firstEvidence][1] {
			end = matches[firstConfig][0]
		}
		evidenceVal = cleanValidationFieldValue(trimmed[matches[firstEvidence][1]:end])
	}

	switch {
	case configVal == "" && evidenceVal == "":
		return fmt.Errorf("validation %s for %s requires both config and evidence in text (e.g. \"config: <env/flags>; evidence: <observed result>\")", kind, ref)
	case configVal == "":
		return fmt.Errorf("validation %s for %s requires non-empty config in text (e.g. \"config: <env/flags>; evidence: <observed result>\")", kind, ref)
	case evidenceVal == "":
		return fmt.Errorf("validation %s for %s requires non-empty evidence in text (e.g. \"config: <env/flags>; evidence: <observed result>\")", kind, ref)
	default:
		return nil
	}
}

func cleanValidationFieldValue(raw string) string {
	return strings.Trim(raw, " \t\r\n;:,|*-()[]")
}

func latestBuildEntries(board []Entry) map[string]*buildValidationState {
	latest := make(map[string]*buildValidationState)
	for i, ent := range board {
		if !strings.EqualFold(strings.TrimSpace(ent.Kind), validationKindBuild) {
			continue
		}
		ref := strings.TrimSpace(ent.Ref)
		if ref == "" {
			continue
		}
		base, ver, _ := collabSplitVersionRef(ref)
		key := strings.ToLower(strings.TrimSpace(base))
		if key == "" {
			continue
		}
		cur, ok := latest[key]
		if !ok || ver > cur.version || (ver == cur.version && i > cur.buildIdx) {
			latest[key] = &buildValidationState{
				base:     key,
				ref:      ref,
				version:  ver,
				buildIdx: i,
			}
		}
	}
	return latest
}

func collectBuildValidationStates(board []Entry) map[string]*buildValidationState {
	latest := latestBuildEntries(board)
	if len(latest) == 0 {
		return nil
	}

	for i, ent := range board {
		kind := strings.ToLower(strings.TrimSpace(ent.Kind))
		ref := strings.TrimSpace(ent.Ref)

		switch kind {
		case validationKindPass, validationKindFail:
			if ref == "" {
				continue
			}
			base, _, _ := collabSplitVersionRef(ref)
			key := strings.ToLower(strings.TrimSpace(base))
			st, ok := latest[key]
			if !ok || i <= st.buildIdx || st.ref != ref {
				continue
			}
			st.outcome = kind

		case validationKindBlocker:
			if strings.TrimSpace(ent.Text) == "" {
				continue
			}
			if ref == "" {
				for _, st := range latest {
					if i > st.buildIdx && st.outcome != validationKindPass {
						st.outcome = "blocked"
					}
				}
				continue
			}
			base, ver, hasVer := collabSplitVersionRef(ref)
			key := strings.ToLower(strings.TrimSpace(base))
			if st, ok := latest[key]; ok {
				if i > st.buildIdx && st.outcome != validationKindPass && (!hasVer || ver >= st.version) {
					st.outcome = "blocked"
				}
				continue
			}
			for _, st := range latest {
				if i > st.buildIdx && st.outcome != validationKindPass {
					st.outcome = "blocked"
				}
			}
		}
	}
	return latest
}
