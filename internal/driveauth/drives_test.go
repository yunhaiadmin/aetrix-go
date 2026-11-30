package driveauth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiscoverDrives(t *testing.T) {
	conf := `
# 注释行
[MP]
type = drive
team_drive = DRIVE_A

[paul]
type = drive
team_drive = DRIVE_A

[pers]
type = drive
scope = drive
token = {"access_token":"x"}

[local]
type = local

[upper]
type = Drive
team_drive = DRIVE_B
`
	path := filepath.Join(t.TempDir(), "rclone.conf")
	if err := os.WriteFile(path, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	drives, err := DiscoverDrives(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(drives) != 3 {
		t.Fatalf("drives = %+v, want 3", drives)
	}
	if drives[0].DriveID != "DRIVE_A" || len(drives[0].Remotes) != 2 ||
		drives[0].Remotes[0] != "MP" || drives[0].Remotes[1] != "paul" {
		t.Fatalf("drive0 = %+v", drives[0])
	}
	if drives[1].DriveID != "myDrive:pers" || drives[1].Remotes[0] != "pers" {
		t.Fatalf("drive1 = %+v", drives[1])
	}
	// type 值大小写不敏感（Python .strip().lower()）。
	if drives[2].DriveID != "DRIVE_B" {
		t.Fatalf("drive2 = %+v", drives[2])
	}
	if _, err := DiscoverDrives(filepath.Join(t.TempDir(), "missing.conf")); err == nil {
		t.Fatal("missing conf should error")
	}
}
