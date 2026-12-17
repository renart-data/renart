package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	webmodel "renart/internal/web/model"
)

func writeConfigDefaultsFixture(t *testing.T, pipelineYAML string) (string, string) {
	t.Helper()
	workspaceRoot := t.TempDir()
	pipelineRoot := filepath.Join(workspaceRoot, "analytics")
	require.NoError(t, os.MkdirAll(pipelineRoot, 0o755))
	path := filepath.Join(pipelineRoot, "pipeline.yml")
	require.NoError(t, os.WriteFile(path, []byte(pipelineYAML), 0o644))
	return workspaceRoot, path
}

func TestPipelineServiceUpdateConfigKeepsDefaultBlockKeysItDoesNotManage(t *testing.T) {
	workspaceRoot, path := writeConfigDefaultsFixture(t, `name: analytics
retries: 2
default:
  type: duckdb.sql
  retries: 4
  rerun_cooldown: 30
`)
	service := NewPipelineService(workspaceRoot)

	_, response, err := service.UpdateConfig(context.Background(), EncodeID("analytics"), webmodel.UpdatePipelineConfigRequest{
		Name:        "analytics",
		Retries:     2,
		Concurrency: 1,
		Defaults:    webmodel.PipelineConfigDefaults{RerunCooldown: intPtr(45)},
	})
	require.NoError(t, err)
	require.NotNil(t, response)
	require.NotNil(t, response.Defaults.RerunCooldown)
	assert.Equal(t, 45, *response.Defaults.RerunCooldown)

	raw, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	text := string(raw)
	assert.Contains(t, text, "retries: 4", "default.retries is a policy the settings form must not erase")
	assert.Contains(t, text, "type: duckdb.sql")
	assert.Contains(t, text, "rerun_cooldown: 45")
}

func TestPipelineServiceUpdateConfigRemovesTheDefaultBlockWhenNothingIsLeft(t *testing.T) {
	workspaceRoot, path := writeConfigDefaultsFixture(t, "name: analytics\ndefault:\n  rerun_cooldown: 30\n")
	service := NewPipelineService(workspaceRoot)

	_, _, err := service.UpdateConfig(context.Background(), EncodeID("analytics"), webmodel.UpdatePipelineConfigRequest{
		Name:        "analytics",
		Concurrency: 1,
	})
	require.NoError(t, err)

	raw, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.NotContains(t, string(raw), "default:")
	assert.NotContains(t, string(raw), "rerun_cooldown")
}

func TestPipelineServiceUpdateConfigRoundTripsPipelineRetries(t *testing.T) {
	workspaceRoot, path := writeConfigDefaultsFixture(t, "name: analytics\n")
	service := NewPipelineService(workspaceRoot)

	_, response, err := service.UpdateConfig(context.Background(), EncodeID("analytics"), webmodel.UpdatePipelineConfigRequest{
		Name:        "analytics",
		Retries:     3,
		Concurrency: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, response.Retries)

	raw, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Contains(t, string(raw), "retries: 3")
}
