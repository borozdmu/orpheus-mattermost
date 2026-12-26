package config

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// Keep the exact pre-bundle workflow digest as the prefix. Only the file
// transition path may compare that prefix. Admission uses the whole revision.
const skillSuffix = ":skills:"

var skillHash = regexp.MustCompile("^[0-9a-f]{64}$")

type skillRevision struct {
	template string
	previous bool
}

func (w Workflow) validateSkillBundle() error {
	if w.SkillBundleSHA256 == "" && len(w.CompatibleSandboxTemplates) == 0 {
		return nil
	}
	if !skillHash.MatchString(w.SkillBundleSHA256) {
		return errors.New("skill_bundle_sha256 must be a lowercase SHA-256 digest")
	}
	if w.OrdinaryUse() || w.Access.LocalPolicy() || w.Access != nil && w.Access.ConnectorInput {
		return errors.New("skill bundles require standard Mattermost file hooks")
	}
	slices.Sort(w.CompatibleSandboxTemplates)
	for i, name := range w.CompatibleSandboxTemplates {
		if name == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\x00\r\n*?[]") ||
			name == w.SandboxTemplate || i > 0 && w.CompatibleSandboxTemplates[i-1] == name {
			return errors.New("compatible_sandbox_templates must name distinct previous templates")
		}
	}
	return nil
}

// SkillDigest identifies a marked release even after the operator drops the
// bundle settings. An unmarked release cannot silently keep those commands.
func SkillDigest(revision string) string {
	if i := strings.LastIndex(revision, skillSuffix); i >= 0 && skillHash.MatchString(revision[i+len(skillSuffix):]) {
		return revision[i+len(skillSuffix):]
	}
	return ""
}

// Match only a complete known revision. A suffix identifies the exact reviewed
// commands to reconstruct, never executable input supplied by the conversation.
func (w Workflow) skillRevision(revision string) (skillRevision, string, bool) {
	digest := SkillDigest(revision)
	if digest != "" {
		revision = strings.TrimSuffix(revision, skillSuffix+digest)
	}
	r, ok := w.skillRevisions[revision]
	return r, digest, ok && (!r.previous || digest == "")
}

// SkillSource checks both ends of a retained session. The first input must
// match Core's physical template. The latest run may already use a later pair.
func (w Workflow) SkillSource(template, first, last string) (digest string, previous, ok bool) {
	if w.SkillBundleSHA256 == "" {
		return "", false, false
	}
	start, _, matched := w.skillRevision(first)
	if !matched || start.template != template {
		return "", false, false
	}
	end, digest, matched := w.skillRevision(last)
	return digest, end.previous, matched && (digest != "" || end.template == template)
}
