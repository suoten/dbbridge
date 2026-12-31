package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"

	types "dbbridge/pkg"
)

type pluginReportSource struct {
	types.DatabaseAdapter
	plugins []types.PluginMeta
	listErr error
}

func (s *pluginReportSource) ListPlugins(context.Context) ([]types.PluginMeta, error) {
	return s.plugins, s.listErr
}

func (*pluginReportSource) CreatePluginDDL(plugin types.PluginMeta) (string, error) {
	return "CREATE EXTENSION " + plugin.Name, nil
}

type pluginReportTarget struct {
	types.DatabaseAdapter
}

func (*pluginReportTarget) ListPlugins(context.Context) ([]types.PluginMeta, error) {
	return nil, nil
}

func (*pluginReportTarget) CreatePluginDDL(plugin types.PluginMeta) (string, error) {
	return "CREATE EXTENSION " + plugin.Name, nil
}

type enumReportSource struct {
	types.DatabaseAdapter
	enums []types.EnumTypeMeta
	err   error
}

func (s *enumReportSource) EnumTypes(context.Context, []string) ([]types.EnumTypeMeta, error) {
	return s.enums, s.err
}

func (*enumReportSource) EnsureEnumType(context.Context, types.EnumTypeMeta) (bool, int, error) {
	return false, 0, nil
}

type enumReportTarget struct {
	types.DatabaseAdapter
	err error
}

func (*enumReportTarget) EnumTypes(context.Context, []string) ([]types.EnumTypeMeta, error) {
	return nil, nil
}

func (t *enumReportTarget) EnsureEnumType(context.Context, types.EnumTypeMeta) (bool, int, error) {
	return false, 0, t.err
}

func TestMigratePluginsReportsSourceListFailure(t *testing.T) {
	listErr := errors.New("permission denied")
	report := &types.MigrationReport{}
	o := &Orchestrator{
		sourceAdapter: &pluginReportSource{listErr: listErr},
		targetAdapter: &pluginReportTarget{},
	}
	o.migratePlugins(context.Background(), report)

	if len(report.PluginErrors) != 1 || !strings.Contains(report.PluginErrors[0], listErr.Error()) {
		t.Fatalf("PluginErrors = %#v, want source list failure", report.PluginErrors)
	}
	if err := postProcessingError(report); err == nil {
		t.Fatal("plugin discovery failure must make the post-processing result partial")
	}
}

func TestMigratePluginsReportsUnsupportedTarget(t *testing.T) {
	report := &types.MigrationReport{}
	o := &Orchestrator{
		config: types.MigrationConfig{Target: types.ConnectionConfig{Type: types.SQLite}},
		sourceAdapter: &pluginReportSource{plugins: []types.PluginMeta{
			{Name: "postgis"}, {Name: "hstore"},
		}},
		targetAdapter: &struct{ types.DatabaseAdapter }{},
	}
	o.migratePlugins(context.Background(), report)

	if len(report.PluginErrors) != 1 {
		t.Fatalf("PluginErrors = %#v, want one unsupported-target error", report.PluginErrors)
	}
	for _, name := range []string{"postgis", "hstore"} {
		if !strings.Contains(report.PluginErrors[0], name) {
			t.Errorf("unsupported-target error %q does not name %s", report.PluginErrors[0], name)
		}
	}
}

func TestMigratePluginsReportsPendingPluginsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	report := &types.MigrationReport{}
	o := &Orchestrator{
		sourceAdapter: &pluginReportSource{plugins: []types.PluginMeta{{Name: "postgis"}, {Name: "hstore"}}},
		targetAdapter: &pluginReportTarget{},
	}
	o.migratePlugins(ctx, report)

	if len(report.PluginErrors) != 2 {
		t.Fatalf("PluginErrors = %#v, want both pending plugins", report.PluginErrors)
	}
	if err := postProcessingError(report); err == nil {
		t.Fatal("cancelled plugin work must be visible as incomplete post-processing")
	}
}

func TestMigrateEnumTypesReportsFailuresAsWarnings(t *testing.T) {
	enumErr := errors.New("type is read-only")
	report := &types.MigrationReport{}
	o := &Orchestrator{
		sourceAdapter: &enumReportSource{enums: []types.EnumTypeMeta{{Name: "order_state", Labels: []string{"new", "done"}}}},
		targetAdapter: &enumReportTarget{err: enumErr},
		activeReport:  report,
	}
	o.migrateEnumTypes(context.Background(), []string{"orders"})

	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], "order_state") || !strings.Contains(report.Warnings[0], enumErr.Error()) {
		t.Fatalf("Warnings = %#v, want enum failure", report.Warnings)
	}
}

func TestMigrateEnumTypesReportsSourceReadFailureAsWarning(t *testing.T) {
	readErr := errors.New("catalog unavailable")
	report := &types.MigrationReport{}
	o := &Orchestrator{
		sourceAdapter: &enumReportSource{err: readErr},
		targetAdapter: &enumReportTarget{},
		activeReport:  report,
	}
	o.migrateEnumTypes(context.Background(), []string{"orders"})

	if len(report.Warnings) != 1 || !strings.Contains(report.Warnings[0], readErr.Error()) {
		t.Fatalf("Warnings = %#v, want enum discovery failure", report.Warnings)
	}
}
