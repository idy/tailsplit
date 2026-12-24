//go:build darwin

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDarwinUpdateWorkerActivationAndRollback(t *testing.T) {
	var scenarios []struct {
		name      string
		reconnect bool
	}
	for _, name := range []string{"activate", "no permission to proceed", "activation fails", "relaunch fails", "signature fails"} {
		for _, reconnect := range []bool{false, true} {
			scenarios = append(scenarios, struct {
				name      string
				reconnect bool
			}{name, reconnect})
		}
	}
	for _, test := range scenarios {
		scenario := test.name
		t.Run(fmt.Sprintf("%s/reconnect=%t", scenario, test.reconnect), func(t *testing.T) {
			root := t.TempDir()
			work := filepath.Join(root, "private download")
			target := filepath.Join(root, "Applications", "TailSplit.app")
			source := filepath.Join(work, "extracted", "TailSplit.app")
			for _, app := range []string{target, source} {
				if err := os.MkdirAll(filepath.Join(app, "Contents"), 0o755); err != nil {
					t.Fatal(err)
				}
				plist := `<?xml version="1.0"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>im.lbv.tailsplit</string><key>CFBundleShortVersionString</key><string>0.6.3</string></dict></plist>`
				if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(target, "version"), []byte("old"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(source, "version"), []byte("new"), 0o644); err != nil {
				t.Fatal(err)
			}
			launchLog := filepath.Join(root, "launch.log")
			launcher := filepath.Join(root, "open-app")
			launchScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> " + shellQuote(launchLog) + "\n"
			if scenario == "relaunch fails" {
				launchScript += "[ -f " + shellQuote(launchLog+".once") + " ] || { touch " + shellQuote(launchLog+".once") + "; exit 1; }\n"
			}
			launchScript += "exit 0\n"
			if err := os.WriteFile(launcher, []byte(launchScript), 0o700); err != nil {
				t.Fatal(err)
			}
			// Like codesign, the fake takes -R only as requirement text starting
			// with "="; a bare argument would name a requirement file.
			codesign := filepath.Join(root, "codesign")
			codesignScript := "#!/bin/sh\nwhile [ $# -gt 1 ]; do\n  if [ \"$1\" = -R ]; then case \"$2\" in =*) exit 0;; esac; fi\n  shift\ndone\nexit 1\n"
			if scenario == "signature fails" {
				codesignScript = "#!/bin/sh\nexit 3\n"
			}
			if err := os.WriteFile(codesign, []byte(codesignScript), 0o700); err != nil {
				t.Fatal(err)
			}
			script := strings.NewReplacer("/usr/bin/codesign", shellQuote(codesign), "/usr/sbin/spctl", "/usr/bin/true", "/usr/bin/open", shellQuote(launcher), "$(/usr/bin/id -u)", "501", "/bin/sleep 1", "/bin/sleep 0.01").Replace(darwinUpdateScript)
			if scenario == "activation fails" {
				mover := filepath.Join(root, "move-app")
				moveScript := "#!/bin/sh\ncase \"$1\" in */.tailsplit-update.*/TailSplit.app) exit 1;; esac\nexec /bin/mv \"$@\"\n"
				if err := os.WriteFile(mover, []byte(moveScript), 0o700); err != nil {
					t.Fatal(err)
				}
				script = strings.ReplaceAll(script, "/bin/mv", shellQuote(mover))
			}
			parent := exec.Command("/bin/sleep", "30")
			if err := parent.Start(); err != nil {
				t.Fatal(err)
			}
			var stopOnce sync.Once
			stopParent := func() { stopOnce.Do(func() { _ = parent.Process.Kill(); _ = parent.Wait() }) }
			defer stopParent()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script, "fixture", work, target, strconv.Itoa(parent.Process.Pid), "501", "config with ' quotes.yaml", "logs/tailsplit.log", "fixture-requirement", "0.6.3")
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			if scenario != "signature fails" {
				ready := false
				deadline := time.Now().Add(5 * time.Second)
				for time.Now().Before(deadline) {
					if _, err := os.Stat(filepath.Join(work, "ready")); err == nil {
						ready = true
						break
					}
					time.Sleep(time.Millisecond)
				}
				if !ready {
					_ = cmd.Process.Kill()
					<-done
					t.Fatalf("worker did not stage app: %s", output.String())
				}
				if scenario != "no permission to proceed" {
					choice := "--no-connect"
					if test.reconnect {
						choice = strings.Repeat("a", 64)
					}
					if err := os.WriteFile(filepath.Join(work, "proceed"), []byte(choice+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			stopParent()
			err := <-done
			if (err == nil) != (scenario == "activate") {
				t.Fatalf("unexpected worker result %v: %s", err, output.String())
			}
			value, readErr := os.ReadFile(filepath.Join(target, "version"))
			want := "old"
			if scenario == "activate" {
				want = "new"
			}
			if readErr != nil || string(value) != want {
				t.Fatalf("bundle was not activated/restored: %s %v, output=%s", value, readErr, output.String())
			}
			if _, err := os.Stat(work); !os.IsNotExist(err) {
				t.Fatal("worker left the private download directory")
			}
			stages, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".tailsplit-update.*"))
			if len(stages) != 0 {
				t.Fatal("worker left staging directories:", stages)
			}
			launches, _ := os.ReadFile(launchLog)
			if scenario == "activate" || scenario == "activation fails" || scenario == "relaunch fails" {
				argument := desktopUpdateStartArgument(test.reconnect)
				other := desktopUpdateStartArgument(!test.reconnect)
				if !bytes.Contains(launches, []byte(argument+"\n")) || bytes.Contains(launches, []byte(other+"\n")) || !bytes.Contains(launches, []byte("config with ' quotes.yaml")) {
					t.Fatal("relaunch lost connection intent or literal arguments:", string(launches))
				}
				if test.reconnect && !bytes.Contains(launches, []byte("--update-revision\n"+strings.Repeat("a", 64)+"\n")) {
					t.Fatal("relaunch lost the active configuration revision:", string(launches))
				}
			}
			if (scenario == "activation fails" || scenario == "relaunch fails") && !bytes.Contains(launches, []byte("--update-failed")) {
				t.Fatal("old app did not receive failure notification")
			}
		})
	}
}

func TestDarwinSignatureCheckPassesRequirementText(t *testing.T) {
	// The real codesign reads a bare -R argument as a requirement file. With
	// the text form, Apple's own app meets an Apple anchor but not our identity.
	const app = "/System/Applications/Calculator.app"
	if err := verifyDarwinSignature(context.Background(), app, "anchor apple"); err != nil {
		t.Fatal("Apple's app failed its own anchor requirement:", err)
	}
	if verifyDarwinSignature(context.Background(), app, `anchor apple generic and identifier "im.lbv.tailsplit"`) == nil {
		t.Fatal("accepted another app's identifier")
	}
}

func TestDarwinUpdateRequiresInstalledApp(t *testing.T) {
	for _, path := range []string{"/tmp/tailsplit-tray", "/tmp/TailSplit.app/tailsplit-tray", "/private/var/AppTranslocation/random/TailSplit.app/Contents/MacOS/tailsplit-tray"} {
		if _, err := installedDarwinApp(path); err == nil {
			t.Fatal("accepted noninstalled app:", path)
		}
	}
}

func TestDarwinUpdateWorkerAbortsPromptlyWhileParentAlive(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "private download")
	target := filepath.Join(root, "Applications", "TailSplit.app")
	source := filepath.Join(work, "extracted", "TailSplit.app")
	for _, app := range []string{target, source} {
		if err := os.MkdirAll(filepath.Join(app, "Contents"), 0o755); err != nil {
			t.Fatal(err)
		}
		plist := `<?xml version="1.0"?><plist version="1.0"><dict><key>CFBundleIdentifier</key><string>im.lbv.tailsplit</string><key>CFBundleShortVersionString</key><string>0.6.3</string></dict></plist>`
		if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(target, "version"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "version"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	launchLog := filepath.Join(root, "launch.log")
	launcher := filepath.Join(root, "open-app")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> "+shellQuote(launchLog)+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	codesign := filepath.Join(root, "codesign")
	if err := os.WriteFile(codesign, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Keep the real 1-second sleep: abort must finish in seconds rather than
	// waiting out the 90-second parent-exit timeout.
	script := strings.NewReplacer("/usr/bin/codesign", shellQuote(codesign), "/usr/sbin/spctl", "/usr/bin/true", "/usr/bin/open", shellQuote(launcher), "$(/usr/bin/id -u)", "501").Replace(darwinUpdateScript)
	parent := exec.Command("/bin/sleep", "30")
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = parent.Process.Kill(); _ = parent.Wait() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script, "fixture", work, target, strconv.Itoa(parent.Process.Pid), "501", "config.yaml", "logs/tailsplit.log", "fixture-requirement", "0.6.3")
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(work, "ready")); err == nil {
			ready = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !ready {
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("worker did not reach ready: %s", output.String())
	}
	if err := os.WriteFile(filepath.Join(work, "abort"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("aborted worker exited with success")
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatal("aborted worker did not exit promptly while parent remained alive")
	}
	if value, err := os.ReadFile(filepath.Join(target, "version")); err != nil || string(value) != "old" {
		t.Fatalf("aborted worker modified target app: %s %v", value, err)
	}
	if _, err := os.Stat(work); !os.IsNotExist(err) {
		t.Fatal("aborted worker left download directory behind")
	}
	if stages, _ := filepath.Glob(filepath.Join(filepath.Dir(target), ".tailsplit-update.*")); len(stages) != 0 {
		t.Fatal("aborted worker left staging directories behind:", stages)
	}
	if _, err := os.Stat(launchLog); !os.IsNotExist(err) {
		t.Fatal("aborted worker unexpectedly relaunched app")
	}
}
