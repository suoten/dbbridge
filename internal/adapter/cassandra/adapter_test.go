package cassandra

import "testing"

func TestValidateRestoreTarget(t *testing.T) {
 tests := []struct {
  name string
  backupExists bool
  targetExists bool
  wantErr bool
 }{
  {name: "backup and empty target", backupExists: true, targetExists: false, wantErr: false},
  {name: "missing backup", backupExists: false, targetExists: false, wantErr: true},
  {name: "existing target", backupExists: true, targetExists: true, wantErr: true},
  {name: "missing backup and existing target", backupExists: false, targetExists: true, wantErr: true},
 }
 for _, tt := range tests {
  t.Run(tt.name, func(t *testing.T) {
   err := validateRestoreTarget(tt.backupExists, tt.targetExists)
   if (err != nil) != tt.wantErr {
    t.Fatalf("validateRestoreTarget() error = %v, wantErr %v", err, tt.wantErr)
   }
  })
 }
}
