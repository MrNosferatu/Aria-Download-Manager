package remote

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/config"
)

// The phone's copy is deleted only when this computer's is whole.
func TestDeleteAfterCopyNeedsAWholeCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cfg.yaml")
	if err := os.WriteFile(path, []byte("remote: {delete_after_copy: true}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.New(path)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("the whole file")
	sum := sha256.Sum256(data)
	good := hex.EncodeToString(sum[:])

	run := func(name, part, sha string, short bool) bool {
		e := NewEngine(cfg, t.TempDir(), nil, nil)
		e.Me = GenerateIdentity()
		ch, err := NewChannel(e.Me, GenerateIdentity().PK)
		if err != nil {
			t.Fatal(err)
		}
		dev := &Device{ID: "phone", Channel: ch, Jobs: newOrdered(), Pending: newOrdered(),
			Copied: map[string]string{}, Removing: map[string]bool{}}
		dev.Jobs.set("j", map[string]any{"job_id": "j", "status": "done", "name": name})
		fh, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		e.copies["j"] = &copyJob{jobID: "j", final: filepath.Join(dir, name), part: part, fh: fh, sha: sha256.New(), short: short}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.onChunk(dev, map[string]any{"job_id": "j", "offset": int64(0), "data": base64.StdEncoding.EncodeToString(data)})
		e.onEnd(dev, map[string]any{"job_id": "j", "size": int64(len(data)), "sha256": sha})
		if e.saveTimer != nil {
			e.saveTimer.Stop()
		}
		return dev.Removing["j"]
	}
	if !run("ok", filepath.Join(dir, "ok.part"), good, false) {
		t.Error("a whole copy did not delete the phone's")
	}
	if run("bad", filepath.Join(dir, "bad.part"), "00", false) {
		t.Error("a copy with the wrong checksum deleted the phone's")
	}
	if run("unsure", filepath.Join(dir, "unsure.part"), "", false) {
		t.Error("a copy without a checksum deleted the phone's")
	}
	if run("short", filepath.Join(dir, "short.part"), good, true) {
		t.Error("a copy missing files deleted the phone's")
	}
	// A full disk: every write to /dev/full fails. (A link: the failed copy
	// removes its part file.)
	full := filepath.Join(dir, "full.part")
	if os.Symlink("/dev/full", full) != nil {
		t.Skip("no /dev/full")
	}
	if run("full", full, good, false) {
		t.Error("a copy the disk had no room for deleted the phone's")
	}
}
