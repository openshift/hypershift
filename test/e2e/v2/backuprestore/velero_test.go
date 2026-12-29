//go:build e2ev2 && backuprestore

package backuprestore

import "testing"

func TestMissingHypershiftPluginActions(t *testing.T) {
	builtin := VeleroPlugin{Name: "velero.io/pod", Kind: "BackupItemAction"}
	backup := VeleroPlugin{Name: HypershiftBackupItemActionName, Kind: "BackupItemAction"}
	restore := VeleroPlugin{Name: HypershiftRestoreItemActionName, Kind: "RestoreItemAction"}

	tests := []struct {
		name        string
		plugins     []VeleroPlugin
		wantMissing int
	}{
		{name: "both actions registered", plugins: []VeleroPlugin{builtin, backup, restore}},
		{
			name: "V2 kinds are accepted",
			plugins: []VeleroPlugin{
				{Name: HypershiftBackupItemActionName, Kind: "BackupItemActionV2"},
				{Name: HypershiftRestoreItemActionName, Kind: "RestoreItemActionV2"},
			},
		},
		{name: "no plugins", wantMissing: 2},
		{name: "only built-in plugins", plugins: []VeleroPlugin{builtin}, wantMissing: 2},
		{name: "restore action missing", plugins: []VeleroPlugin{builtin, backup}, wantMissing: 1},
		{name: "backup action missing", plugins: []VeleroPlugin{builtin, restore}, wantMissing: 1},
		{
			name: "name registered under the wrong kind",
			plugins: []VeleroPlugin{
				{Name: HypershiftBackupItemActionName, Kind: "RestoreItemAction"},
				restore,
			},
			wantMissing: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := missingHypershiftPluginActions(tt.plugins); len(got) != tt.wantMissing {
				t.Fatalf("expected %d missing actions, got %v", tt.wantMissing, got)
			}
		})
	}
}
