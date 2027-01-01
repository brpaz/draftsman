package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/brpaz/draftsman/internal/config"
)

func TestLoad_MissingDefaultPathReturnsDefaults(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), ".draftsman.yml"), false)
	require.NoError(t, err)
	assert.Equal(t, config.Default(), cfg)
}

func TestLoad_MissingExplicitPathErrors(t *testing.T) {
	_, err := config.Load(filepath.Join(t.TempDir(), ".draftsman.yml"), true)
	require.Error(t, err)
}

func TestLoad_OverridesLayerOnDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".draftsman.yml")
	writeFile(t, path, `
mode: multi
skip-changelog-trailer: Ignore-Me
categories:
  - type: fix
    section: Bug Fixes
  - type: feat
    section: New Stuff
  - type: docs
    section: Documentation
`)

	cfg, err := config.Load(path, true)
	require.NoError(t, err)

	assert.Equal(t, config.ModeMulti, cfg.Mode)
	assert.Equal(t, "Ignore-Me", cfg.SkipChangelogTrailer)
	// Full replace, in the order given — reorder (fix before feat) and add
	// (docs) both take effect, not just remap.
	assert.Equal(t, []config.Category{
		{Type: "fix", Section: "Bug Fixes"},
		{Type: "feat", Section: "New Stuff"},
		{Type: "docs", Section: "Documentation"},
	}, cfg.Categories)
	// Untouched field keeps the default.
	assert.Equal(t, config.Default().Template, cfg.Template)
}

func TestDefault_ReleaseStrategyIsDraft(t *testing.T) {
	assert.Equal(t, config.StrategyDraft, config.Default().ReleaseStrategy)
}

func TestLoad_ReleaseStrategyOverridesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".draftsman.yml")
	writeFile(t, path, "release-strategy: pr\n")

	cfg, err := config.Load(path, true)
	require.NoError(t, err)

	assert.Equal(t, config.StrategyPR, cfg.ReleaseStrategy)
	// Orthogonal to mode: untouched field keeps its own default.
	assert.Equal(t, config.ModeSingle, cfg.Mode)
}

func TestLoad_PackageVersionFileOverride(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".draftsman.yml")
	writeFile(t, path, `
mode: multi
packages:
  - path: api
    name: api
    version-file: version.txt
`)

	cfg, err := config.Load(path, true)
	require.NoError(t, err)

	require.Len(t, cfg.Packages, 1)
	assert.Equal(t, "version.txt", cfg.Packages[0].VersionFile)
}

func TestLoad_FooterFalseOverridesDefault(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".draftsman.yml")
	writeFile(t, path, "footer: false\n")

	cfg, err := config.Load(path, true)
	require.NoError(t, err)

	require.NotNil(t, cfg.Footer)
	assert.False(t, *cfg.Footer)
	assert.False(t, cfg.FooterEnabled())
}

func TestFooterEnabled_DefaultsTrueWhenNil(t *testing.T) {
	cfg := &config.Config{}
	assert.True(t, cfg.FooterEnabled(), "a Config not built through Default/Load must not panic or default to disabled")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestLoad_ReadsBreakingSectionAndCollapseAfter(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".draftsman.yml")
	require.NoError(t, os.WriteFile(path, []byte(`
breaking-section: Breaking Changes
categories:
  - type: feat
    section: Features
    collapse-after: 5
`), 0o644))

	cfg, err := config.Load(path, true)
	require.NoError(t, err)

	require.Equal(t, "Breaking Changes", cfg.BreakingSection)
	require.Equal(t, 5, cfg.Categories[0].CollapseAfter)
}
