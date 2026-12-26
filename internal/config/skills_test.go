package config

import (
	"strings"
	"testing"
)

func TestSkillBundleSettings(t *testing.T) {
	hash := strings.Repeat("a", 64)
	dir := t.TempDir()
	loadSettings := func(settings string) (Config, error) {
		t.Helper()
		writeWorkflow(t, dir, "assistant.md", strings.Replace(workflowText(t), "---\n", "---\n"+settings+"\n", 1))
		return example(t, map[string]string{"WORKFLOWS_DIR": dir})
	}
	for _, bad := range []string{
		"skill_bundle_sha256: " + hash[:63],
		"skill_bundle_sha256: " + strings.ToUpper(hash),
		"skill_bundle_sha256: " + hash + "x",
		"compatible_sandbox_templates: [old]",
		"skill_bundle_sha256: " + hash + "\ncompatible_sandbox_templates: ['*']",
		"skill_bundle_sha256: " + hash + "\ncompatible_sandbox_templates: ['']",
		"skill_bundle_sha256: " + hash + "\ncompatible_sandbox_templates: [old,old]",
		"skill_bundle_sha256: " + hash + "\ncompatible_sandbox_templates: [your-template-with-python3]",
	} {
		if _, err := loadSettings(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	c, err := loadSettings("skill_bundle_sha256: " + hash + "\ncompatible_sandbox_templates: [old, older]")
	if err != nil || c.Workflows[0].SkillBundleSHA256 != hash || len(c.Workflows[0].CompatibleSandboxTemplates) != 2 {
		t.Fatal("bundle settings not loaded", err)
	}
	for _, mode := range []Access{{ConnectorInput: true}, {ChannelOnly: true}, {LocalServices: true}} {
		w := c.Workflows[0]
		w.Access = &mode
		if w.validateSkillBundle() == nil {
			t.Fatal("replaced a credential-free hook")
		}
	}
}

func TestSkillBundleMatchesOnlyTemplateChange(t *testing.T) {
	c, err := example(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	old := c.Workflows[0]
	target := old
	target.SandboxTemplate = "next"
	target.SkillBundleSHA256 = strings.Repeat("a", 64)
	target.CompatibleSandboxTemplates = []string{old.SandboxTemplate}
	c.Workflows[0] = target
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	next := c.Workflows[0]
	const previous = "1:9c96d108040d6bbad9e06ed69f350cc3c3fce0730c649260852ab302d399747c"
	for _, rev := range []string{old.EffectiveRevision, previous} {
		_, prior, ok := next.SkillSource(old.SandboxTemplate, rev, rev)
		if !ok || prior != (rev == previous) || next.RetainsRevision(rev) || next.PreviousFileRevision(rev) {
			t.Fatal("wrong compatibility or admission for old template")
		}
		for _, bad := range []string{"", "unlisted", "next"} {
			if _, _, ok := next.SkillSource(bad, rev, rev); ok {
				t.Fatal("wrong physical template accepted")
			}
		}
		if _, _, ok := next.SkillSource(old.SandboxTemplate, rev, "unknown"); ok {
			t.Fatal("unknown latest run")
		}
	}
	for name, edit := range map[string]func(*Workflow){
		"instructions": func(w *Workflow) { w.Instructions += " changed" },
		"timeout":      func(w *Workflow) { w.HookTimeoutSeconds++ },
		"profile":      func(w *Workflow) { w.Profile += "-other" },
		"revision":     func(w *Workflow) { w.Revision += "2" },
		"services":     func(w *Workflow) { w.Services = []string{"extra"} },
		"limits":       func(w *Workflow) { w.Files.MaxOutputBytes-- },
		"unlisted":     func(w *Workflow) { w.CompatibleSandboxTemplates = []string{"elsewhere"} },
	} {
		c.Workflows[0] = next
		edit(&c.Workflows[0])
		if err := c.validate(); err != nil {
			t.Fatal(name, err)
		}
		if _, _, ok := c.Workflows[0].SkillSource(old.SandboxTemplate, old.EffectiveRevision, old.EffectiveRevision); ok {
			t.Errorf("%s unexpectedly retained the old session", name)
		}
	}
}
