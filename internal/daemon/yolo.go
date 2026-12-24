package daemon

import (
	"os"
	"path/filepath"
)

// yoloDir holds one empty file per agy or Claude conversation whose owner
// launches run with the harness's own permission skip
// (--dangerously-skip-permissions). Only the CTO turns it on, and the marker
// lives in the state directory, so an automatic resume after a daemon or
// machine restart passes the skip again. A CTO restart without yolo removes it.
const yoloDir = "yolo"

// yoloPath is the marker of one conversation. It is empty when there is no
// state directory or the harness or conversation ID is not a safe file name.
func yoloPath(stateDir, harness, native string) string {
	if !safeMarkerPart(harness) || !safeMarkerPart(native) {
		return ""
	}
	return filepath.Join(stateDir, yoloDir, harness+"-"+native)
}

// yoloOn says whether launches of this conversation pass the harness's own
// permission skip. Any error reads as no.
func (d *Daemon) yoloOn(harness, native string) bool {
	p := yoloPath(d.cfg.StateDir, harness, native)
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// rememberYolo records the skip for this conversation. A failure only costs a
// later resume the skip, so it is logged and not returned.
func (d *Daemon) rememberYolo(harness, native string) {
	p := yoloPath(d.cfg.StateDir, harness, native)
	if p == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		d.Logf("yolo marker for %s: %v", native, err)
		return
	}
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		d.Logf("yolo marker for %s: %v", native, err)
	}
}

// forgetYolo removes the skip of this conversation. A CTO restart without
// yolo calls it, so the next launch asks for permissions again.
func (d *Daemon) forgetYolo(harness, native string) {
	p := yoloPath(d.cfg.StateDir, harness, native)
	if p == "" {
		return
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		d.Logf("yolo marker for %s: %v", native, err)
	}
}

// applyYolo sets the conversation's skip exactly as want says. nil leaves the
// record alone, which is what a plain resume does. A harness without a skip
// has no record.
func (d *Daemon) applyYolo(harness, native string, want *bool) {
	if want == nil || native == "" || !yoloHarness(harness) {
		return
	}
	if *want {
		d.rememberYolo(harness, native)
		return
	}
	d.forgetYolo(harness, native)
}

// moveYolo follows a conversation whose harness gave it a new native ID on a
// resume, such as a Claude copy.
func (d *Daemon) moveYolo(harness, oldNative, newNative string) {
	if oldNative == "" || newNative == "" || oldNative == newNative {
		return
	}
	if !d.yoloOn(harness, oldNative) {
		return
	}
	d.rememberYolo(harness, newNative)
	d.forgetYolo(harness, oldNative)
}

// yoloWanted reads an optional start or resume choice. nil and false mean no.
func yoloWanted(p *bool) bool {
	return p != nil && *p
}

// yoloHarness says whether yolo applies to this harness. Codex already resumes
// with its own bypass flag, and Pi and OpenCode have no skip to add.
func yoloHarness(harness string) bool {
	return harness == "agy" || harness == "claude"
}
