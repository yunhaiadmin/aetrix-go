// Go 侧驱动（s0mountcreds 双向对拍）。
//
// 模式 open: 读 Python 密封的 samples.json，逐条 UnsealCredentialRow
// 回明文，写 py_opened.json。
// 模式 seal: 把同批明文用 Go 密封（fernet-v1 + kek-v1），写
// go_samples.json 供 Python 侧解开核对。
package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"

	"github.com/yunhaiadmin/aetrix-go/internal/mountcreds"
)

type sample struct {
	Name      string `json:"name"`
	Plaintext string `json:"plaintext"`
	Sealed    string `json:"sealed"`
	KeyID     string `json:"key_id"`
}

var plaintexts = []struct{ name, text string }{
	{"cookie115", "UID=12345; CID=abcdef; SEID=xyz789"},
	{"drive_ref", `{"kind": "drive_sa_ref", "ref": "/opt/rclone-sa"}`},
	{"unicode", "凭据-✓-pässwörd"},
}

func creds() *mountcreds.Creds {
	return mountcreds.New(os.Getenv("SECRET_KEY"), os.Getenv("MOUNT_KEK_DIR"), slog.Default())
}

func main() {
	mode := os.Args[1]
	switch mode {
	case "open":
		raw, err := os.ReadFile(os.Args[2])
		if err != nil {
			panic(err)
		}
		var samples []sample
		if err := json.Unmarshal(raw, &samples); err != nil {
			panic(err)
		}
		c := creds()
		opened := map[string]string{}
		for _, s := range samples {
			pt, err := c.UnsealCredentialRow(&mountcreds.CredentialRow{
				SealedCredential: s.Sealed, KeyID: s.KeyID, Status: "active",
			})
			if err != nil {
				panic(fmt.Sprintf("unseal %s: %v", s.Name, err))
			}
			opened[s.Name] = pt
		}
		out, _ := json.MarshalIndent(opened, "", " ")
		if err := os.WriteFile(os.Args[3], out, 0o644); err != nil {
			panic(err)
		}
		fmt.Printf("go opened %d python samples -> %s\n", len(opened), os.Args[3])
	case "seal":
		c := creds()
		var samples []sample
		for _, p := range plaintexts {
			sealed, keyID, err := c.SealSourceCredential(p.text, nil)
			if err != nil {
				panic(err)
			}
			samples = append(samples, sample{Name: p.name + "/fernet", Plaintext: p.text, Sealed: sealed, KeyID: keyID})
			kekID := "testkey"
			sealed, keyID, err = c.SealSourceCredential(p.text, &kekID)
			if err != nil {
				panic(err)
			}
			samples = append(samples, sample{Name: p.name + "/kek", Plaintext: p.text, Sealed: sealed, KeyID: keyID})
		}
		out, _ := json.MarshalIndent(samples, "", " ")
		if err := os.WriteFile(os.Args[2], out, 0o644); err != nil {
			panic(err)
		}
		fmt.Printf("go sealed %d samples -> %s\n", len(samples), os.Args[2])
	default:
		panic("mode must be open|seal")
	}
}
