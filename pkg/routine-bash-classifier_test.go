// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	libtime "github.com/bborbe/time"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/attention-controller/mocks"
	"github.com/bborbe/attention-controller/pkg"
)

const bashSessionID = "11111111-2222-3333-4444-555555555555"

// bashQuestion builds the wrapper's question object for a Bash gate.
//
// ⚠️ FLAT, as the wrapper publishes it — `tool_name` beside `input`, never
// under an `input.arguments` nesting. A fixture in the nested shape would let
// the settle arm pass its tests while refusing every live gate.
func bashQuestion(requestID string, command string) []byte {
	raw, err := json.Marshal(map[string]any{
		"request_id": requestID,
		"tool_name":  "Bash",
		"input":      map[string]any{"command": command},
	})
	Expect(err).NotTo(HaveOccurred())
	return raw
}

// writeFakeClassifier writes an executable /bin/sh fake classifier that appends
// one line to marker per run, then runs body. It stands in for the
// claude-wrapper binary and is invoked with the permission-tier subcommand.
func writeFakeClassifier(dir string, marker string, body string) string {
	script := filepath.Join(dir, "claude-wrapper")
	content := fmt.Sprintf("#!/bin/sh\necho run >> '%s'\n%s\n", marker, body)
	Expect(os.WriteFile(script, []byte(content), 0o755)).To(Succeed())
	return script
}

// markerLines counts the fake's runs; an absent marker is zero runs.
func markerLines(marker string) int {
	content, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return 0
	}
	Expect(err).NotTo(HaveOccurred())
	return strings.Count(string(content), "\n")
}

// testHome is the test process's own home directory, so a case naming an
// ancestor of it holds on every runner (`/Users/…`, `/home/runner`).
func testHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	return home
}

// captureGlog runs fn with glog writing every level to a captured stderr.
func captureGlog(fn func()) string {
	toStderr := flag.Lookup("logtostderr").Value.String()
	verbosity := flag.Lookup("v").Value.String()
	Expect(flag.Set("logtostderr", "true")).To(Succeed())
	Expect(flag.Set("v", "2")).To(Succeed())
	reader, writer, err := os.Pipe()
	Expect(err).NotTo(HaveOccurred())
	original := os.Stderr
	os.Stderr = writer
	done := make(chan string)
	go func() {
		content, _ := io.ReadAll(reader)
		done <- string(content)
	}()
	defer func() {
		os.Stderr = original
		Expect(flag.Set("logtostderr", toStderr)).To(Succeed())
		Expect(flag.Set("v", verbosity)).To(Succeed())
	}()
	fn()
	os.Stderr = original
	Expect(writer.Close()).To(Succeed())
	return <-done
}

var _ = Describe("routine gate settle job Bash rule", func() {
	var (
		ctx       context.Context
		dir       string
		workspace string
		marker    string
		store     *mocks.AttentionStore
		wrapper   *fakeWrapper
		sessions  *fakeSessions
		clock     libtime.CurrentDateTime
		timeout   time.Duration
	)

	newJob := func(script string) pkg.RoutineGateSettleJob {
		policy := pkg.NewRoutinePolicy(nil, pkg.WithRoutineBashClassifier(
			pkg.NewRoutineBashClassifier(
				script, []string{pkg.RoutineBashClassifierSubcommand}, timeout,
			),
			clock,
		))
		return pkg.NewRoutineGateSettleJob(store, wrapper, policy, sessions, time.Hour, clock)
	}
	setCommand := func(requestID string, command string) {
		wrapper.session = &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
			RequestID: requestID,
			Raw:       bashQuestion(requestID, command),
		}}
	}
	heldCarrier := func() string {
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.HeldOutcome))
		return carrier
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		workspace = GinkgoT().TempDir()
		marker = filepath.Join(dir, "runs")
		timeout = 5 * time.Second
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		wrapper = &fakeWrapper{state: pkg.WrapperProbeOK, verdict: pkg.DeliveryOK}
		setCommand("req-1", "ls -la")
		sessions = &fakeSessions{
			entry: pkg.SessionEntry{PID: os.Getpid(), Entrypoint: "sdk-cli", CWD: workspace},
			has:   true,
		}
		clock = libtime.NewCurrentDateTime()
		clock.SetNow(libtime.DateTime(time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)))
	})

	// AC1
	It("allows and delivers an allowlist-tier Bash gate", func() {
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist","form":null,"reason":"x"}'`))
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}))
		Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
		_, id, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(id).To(Equal(pkg.ItemID("item-1")))
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
	})

	// AC2
	DescribeTable("holds a non-allowlist tier",
		func(tier string, carrier string) {
			job := newJob(writeFakeClassifier(dir, marker,
				fmt.Sprintf(`cat >/dev/null; echo '{"tier":"%s","form":null,"reason":"x"}'`, tier)))
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(wrapper.answered).To(BeEmpty())
			Expect(heldCarrier()).To(Equal(carrier))
		},
		Entry("manager", "manager", "tier-manager"),
		Entry("operator", "operator", "tier-operator"),
	)

	// AC3
	DescribeTable(
		"fails closed as tier-error",
		func(body string) {
			job := newJob(writeFakeClassifier(dir, marker, body))
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(wrapper.answered).To(BeEmpty())
			Expect(heldCarrier()).To(Equal("tier-error"))
		},
		Entry("non-zero exit", `cat >/dev/null; echo '{"tier":"allowlist"}'; exit 3`),
		Entry("empty stdout", `cat >/dev/null`),
		Entry("non-JSON stdout", `cat >/dev/null; echo 'allowlist'`),
		Entry("unknown tier", `cat >/dev/null; echo '{"tier":"allow"}'`),
		Entry("missing tier", `cat >/dev/null; echo '{"form":null}'`),
		Entry(
			"two JSON objects",
			`cat >/dev/null; echo '{"tier":"allowlist"}{"tier":"allowlist"}'`,
		),
		Entry(
			"output over the 64 KiB cap",
			`cat >/dev/null; printf '{"tier":"allowlist","reason":"'; head -c 70000 /dev/zero | tr '\0' 'a'; printf '"}'`,
		),
	)

	It("fails closed as tier-error when the script is deleted after construction", func() {
		script := writeFakeClassifier(dir, marker, `echo '{"tier":"allowlist"}'`)
		job := newJob(script)
		Expect(os.Remove(script)).To(Succeed())
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(wrapper.answered).To(BeEmpty())
		Expect(heldCarrier()).To(Equal("tier-error"))
	})

	It("fails closed as tier-error within the deadline when the classifier hangs", func() {
		timeout = 500 * time.Millisecond
		job := newJob(writeFakeClassifier(dir, marker,
			`sleep 10; echo '{"tier":"allowlist"}'`))
		started := time.Now()
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(time.Since(started)).To(BeNumerically("<", timeout+time.Second))
		Expect(wrapper.answered).To(BeEmpty())
		Expect(heldCarrier()).To(Equal("tier-error"))
	})

	// AC4
	Context("guards run before the classifier", func() {
		var job pkg.RoutineGateSettleJob

		BeforeEach(func() {
			job = newJob(writeFakeClassifier(dir, marker,
				`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		})

		It("skips a session with a tty", func() {
			sessions.tty = "/dev/ttys004"
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
		})

		It("skips a dead session", func() {
			sessions.entry.PID = 0
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
		})

		It("skips a session absent from the registry", func() {
			sessions.has = false
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
		})

		It("skips a non-permission item", func() {
			item := permissionItem("item-1")
			item.AnswerMechanism = pkg.MessageAnswerMechanism
			store.ReadReturns(pkg.Items{item}, nil)
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
		})

		DescribeTable("holds a cwd that is not a workspace",
			func(cwd func() string) {
				sessions.entry.CWD = cwd()
				Expect(job.SettleOnce(ctx)).To(Succeed())
				Expect(marker).NotTo(BeAnExistingFile())
				Expect(wrapper.answered).To(BeEmpty())
				Expect(heldCarrier()).To(Equal("bash-cwd-not-workspace"))
			},
			Entry("root", func() string { return "/" }),
			Entry("relative", func() string { return "relative/ws" }),
			Entry("empty", func() string { return "" }),
			Entry("home tree", func() string {
				home, err := os.UserHomeDir()
				Expect(err).NotTo(HaveOccurred())
				return home
			}),
		)
	})

	// AC6
	It("classifies a gate once per hold interval, per command, while it is open", func() {
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"manager"}'`))
		for range 3 {
			Expect(job.SettleOnce(ctx)).To(Succeed())
		}
		Expect(markerLines(marker)).To(Equal(1))

		clock.SetNow(
			clock.Now().Add(libtime.Duration(pkg.RoutineGateHoldRepeatInterval + time.Second)),
		)
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(2))

		setCommand("req-2", "grep -rn foo .")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(3))
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(3))

		store.ReadReturns(pkg.Items{}, nil)
		Expect(job.SettleOnce(ctx)).To(Succeed())
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(4))
	})

	// AC7
	Context("the exec contract", func() {
		var (
			argvFile  string
			stdinFile string
			envFile   string
			job       pkg.RoutineGateSettleJob
		)

		BeforeEach(func() {
			argvFile = filepath.Join(dir, "argv")
			stdinFile = filepath.Join(dir, "stdin")
			envFile = filepath.Join(dir, "env")
			job = newJob(writeFakeClassifier(dir, marker, fmt.Sprintf(
				`printf '%%s\n' "$0" "$@" > '%s'; cat > '%s'; env > '%s'; echo '{"tier":"allowlist"}'`,
				argvFile,
				stdinFile,
				envFile,
			)))
			GinkgoT().Setenv("ATTENTION_STORE_TOKEN", "store-token-marker")
		})

		It(
			"passes the binary, permission-tier subcommand and fixed flags in argv, never the command",
			func() {
				Expect(job.SettleOnce(ctx)).To(Succeed())
				argv, err := os.ReadFile(argvFile)
				Expect(err).NotTo(HaveOccurred())
				script := filepath.Join(dir, "claude-wrapper")
				Expect(string(argv)).To(Equal(
					script + "\npermission-tier\n--tool\nBash\n--input\n-\n",
				))
			},
		)

		DescribeTable("passes the command byte-identical on stdin",
			func(command func() string) {
				setCommand("req-1", command())
				Expect(job.SettleOnce(ctx)).To(Succeed())
				stdin, err := os.ReadFile(stdinFile)
				Expect(err).NotTo(HaveOccurred())
				Expect(string(stdin) == command()).To(BeTrue())
			},
			Entry("one line", func() string { return "ls -la" }),
			Entry("with a newline", func() string { return "ls\ncat README.md" }),
			Entry("a 200 KiB heredoc", func() string {
				return "cat <<'EOF'\n" + strings.Repeat("x", 200*1024) + "\nEOF"
			}),
			Entry("a substitution", func() string { return "ls $(echo src) && rm -rf x" }),
		)

		It("does not hand the child the service's credentials", func() {
			Expect(job.SettleOnce(ctx)).To(Succeed())
			env, err := os.ReadFile(envFile)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(env)).NotTo(ContainSubstring("ATTENTION_STORE_TOKEN"))
			Expect(string(env)).NotTo(ContainSubstring("store-token-marker"))
		})
	})

	// AC3 / security: a compound or substituted command is the classifier's to
	// rate, and a non-allowlist rating is never allowed.
	It("holds a compound $(…) command the classifier rates operator", func() {
		job := newJob(writeFakeClassifier(
			dir,
			marker,
			`case "$(cat)" in *'$('*) echo '{"tier":"operator"}';; *) echo '{"tier":"allowlist"}';; esac`,
		))
		setCommand("req-1", "ls $(cat README.md) && rm -rf build")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(wrapper.answered).To(BeEmpty())
		Expect(heldCarrier()).To(Equal("tier-operator"))
	})

	// AC10
	It("writes neither the command nor the classifier's reason to the log or the store", func() {
		const reasonMarker = "REASON-MARKER-7f3a9c"
		const commandMarker = "COMMAND-MARKER-41be02"
		for _, tier := range []string{"allowlist", "manager", "bogus"} {
			store = &mocks.AttentionStore{}
			store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
			store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
			wrapper.answered = nil
			setCommand("req-1", "ls "+commandMarker)
			job := newJob(writeFakeClassifier(dir, marker, fmt.Sprintf(
				`cat >/dev/null; echo '{"tier":"%s","form":"%s","reason":"%s"}'`,
				tier, reasonMarker, reasonMarker,
			)))
			output := captureGlog(func() {
				Expect(job.SettleOnce(ctx)).To(Succeed())
			})
			Expect(output).To(ContainSubstring("item=item-1"))
			Expect(strings.Count(output, reasonMarker)).To(Equal(0))
			Expect(strings.Count(output, commandMarker)).To(Equal(0))
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
			_, _, carrier, _, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
			Expect(strings.Count(carrier, reasonMarker)).To(Equal(0))
			Expect(strings.Count(carrier, commandMarker)).To(Equal(0))
		}
	})

	// Review round 1: credential paths are held before the classifier runs.
	DescribeTable("holds a command naming a credential path without running the classifier",
		func(command string) {
			job := newJob(writeFakeClassifier(dir, marker,
				`cat >/dev/null; echo '{"tier":"allowlist"}'`))
			setCommand("req-1", command)
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
			Expect(wrapper.answered).To(BeEmpty())
			Expect(heldCarrier()).To(Equal("bash-denied-path"))
		},
		Entry("claude credentials", "cat ~/.claude/.credentials.json"),
		Entry("teamvault config", "head ~/.teamvault.json"),
		Entry("keychains", "ls ~/Library/Keychains"),
		Entry("netrc in any dir", "cat ./sub/.netrc"),
		Entry("git-credentials", "cat .git-credentials"),
		Entry("npmrc", "cat ~/.npmrc"),
		Entry("pypirc", "cat ~/.pypirc"),
		Entry("ssh key", "cat ~/.ssh/id_ed25519"),
		Entry("id_ glob", "cat keys/id_*"),
		Entry("pem", "cat server.pem"),
		Entry("key", "cat tls/server.key"),
		Entry("ssh dir", "ls ~/.ssh"),
		Entry("aws dir", "ls ~/.aws/"),
		Entry("gnupg", "ls ~/.gnupg"),
		Entry("kube", "cat ~/.kube/config"),
		Entry("gh config", "cat ~/.config/gh/hosts.yml"),
		Entry("env file", "cat .env"),
		Entry("env variant", "grep KEY .env.production"),
		Entry("envrc", "cat .envrc"),
		Entry("HOME variable", "ls $HOME/Library/Keychains"),
		Entry("braced HOME variable", "ls ${HOME}/.ssh"),
		Entry("quoted", `cat "$HOME/.teamvault.json"`),
		Entry("flag value", "jq . --rawfile=~/.claude/.credentials.json"),
		Entry("after a pipe", "ls | grep x;cat ~/.netrc"),
		Entry("absolute", "cat /Users/someone/.ssh/id_rsa"),
		// Review round 2: a directory above a credential reads it recursively.
		Entry("home itself", "grep -rh token ~"),
		Entry("home with a slash", "grep -rh token ~/"),
		Entry("HOME variable alone", "grep -r token $HOME"),
		Entry("claude dir", "grep -r accessToken ~/.claude"),
		Entry("an ancestor of home", "grep -r token "+filepath.Dir(testHome())),
		Entry("root", "grep -r token /"),
		Entry("a relative climb to home", "grep -r token ../../../../../../../../.."),
		Entry("claude.json", "jq . ~/.claude.json"),
		Entry("claude.json in any dir", "jq . backup/.claude.json"),
		// Review round 2: shell words are rebuilt before the check.
		Entry("split quoting", `cat "$HOME"/.claude/.creden"tials.json"`),
		Entry("double-quoted piece", `cat .e"nv"`),
		Entry("single-quoted piece", `cat ~/.n'et'rc`),
		Entry("backslash", `cat .\env`),
		Entry("escaped dollar in double quotes", `cat "\$HOME/.netrc"`),
		Entry("unterminated quote", `cat "README.md`),
		// Review round 3: a tilde-prefix the guard cannot resolve fails closed.
		Entry("tilde user", "grep -rh token ~bborbe"),
		Entry("tilde other user", "ls ~root/.ssh"),
		Entry("tilde plus", "ls ~+"),
		Entry("tilde minus", "ls ~-"),
		Entry("tilde user in a flag value", "jq . --rawfile=~root/x"),
	)

	It("holds a home glob that reaches a credential directory", func() {
		home, err := os.UserHomeDir()
		Expect(err).NotTo(HaveOccurred())
		if _, statErr := os.Stat(filepath.Join(home, ".ssh")); statErr != nil {
			Skip("no ~/.ssh on this host")
		}
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		setCommand("req-1", "ls ~/.ss*")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(marker).NotTo(BeAnExistingFile())
		Expect(heldCarrier()).To(Equal("bash-denied-path"))
	})

	It("still classifies a command with no credential path", func() {
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		setCommand("req-1", "grep -rn identity ./pkg/id_test.go README.md")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(1))
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}))
	})

	DescribeTable("holds a gate that disables the sandbox without running the classifier",
		func(value any) {
			job := newJob(writeFakeClassifier(dir, marker,
				`cat >/dev/null; echo '{"tier":"allowlist"}'`))
			raw, err := json.Marshal(map[string]any{
				"request_id": "req-1",
				"tool_name":  "Bash",
				"input": map[string]any{
					"command":                   "ls -la",
					"dangerouslyDisableSandbox": value,
				},
			})
			Expect(err).NotTo(HaveOccurred())
			wrapper.session.Question.Raw = raw
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
			Expect(heldCarrier()).To(Equal("bash-sandbox-disabled"))
		},
		Entry("true", true),
		Entry("a non-boolean", "yes"),
	)

	DescribeTable("holds a cwd that is a system or credential directory",
		func(cwd func() string) {
			sessions.entry.CWD = cwd()
			job := newJob(writeFakeClassifier(dir, marker,
				`cat >/dev/null; echo '{"tier":"allowlist"}'`))
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(marker).NotTo(BeAnExistingFile())
			Expect(heldCarrier()).To(Equal("bash-cwd-not-workspace"))
		},
		Entry("/tmp", func() string { return "/tmp" }),
		Entry("/etc", func() string { return "/etc" }),
		Entry("under /etc", func() string { return "/etc/ssh" }),
		Entry("/var/tmp", func() string { return "/var/tmp" }),
		Entry("under ~/.ssh", func() string {
			home, err := os.UserHomeDir()
			Expect(err).NotTo(HaveOccurred())
			return filepath.Join(home, ".ssh", "keys")
		}),
	)

	It("kills a grandchild that holds stdout open, within the deadline", func() {
		timeout = 500 * time.Millisecond
		pidFile := filepath.Join(dir, "grandchild.pid")
		script := writeFakeClassifier(dir, marker, fmt.Sprintf(
			`if [ "${WD_WARMUP:-}" = "1" ]; then exit 0; fi
cat >/dev/null; sleep 30 & echo $! > '%s'; wait`, pidFile))
		// Warm-up: macOS can take seconds to start a freshly written script under
		// load (measured 2026-12-24: 0.4–2.2 s with eight parallel runs), so the
		// 500 ms deadline could kill the script before it wrote the pid file. One
		// warm-up start makes the measured start ~15 ms.
		warmUp := exec.Command(script)
		warmUp.Env = append(os.Environ(), "WD_WARMUP=1")
		Expect(warmUp.Run()).To(Succeed())
		job := newJob(script)
		started := time.Now()
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(time.Since(started)).To(BeNumerically("<", timeout+time.Second))
		Expect(heldCarrier()).To(Equal("tier-error"))
		content, err := os.ReadFile(pidFile)
		Expect(err).NotTo(HaveOccurred())
		var pid int
		_, err = fmt.Sscanf(strings.TrimSpace(string(content)), "%d", &pid)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			return processDead(pid)
		}).WithTimeout(2 * time.Second).Should(BeTrue())
	})

	It(
		"returns within the deadline when the classifier exits but a grandchild keeps stdout",
		func() {
			timeout = 500 * time.Millisecond
			job := newJob(writeFakeClassifier(dir, marker,
				`cat >/dev/null; sleep 30 & echo '{"tier":"allowlist"}'`))
			started := time.Now()
			Expect(job.SettleOnce(ctx)).To(Succeed())
			Expect(time.Since(started)).To(BeNumerically("<", timeout+time.Second))
			Expect(wrapper.answered).To(BeEmpty())
			Expect(heldCarrier()).To(Equal("tier-error"))
		},
	)

	It("waits for stdout that closes within the deadline after the classifier exits", func() {
		timeout = 5 * time.Second
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; ( sleep 0.6 ) & echo '{"tier":"allowlist"}'`))
		started := time.Now()
		output := captureGlog(func() {
			Expect(job.SettleOnce(ctx)).To(Succeed())
		})
		Expect(time.Since(started)).To(BeNumerically("<", timeout))
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}),
			"the classifier exited with a verdict; a short WaitDelay must not discard it:\n%s", output)
	})

	It("holds a glob with too many wildcard segments without walking the disk", func() {
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		setCommand("req-1", "ls /*/*/*/*/*/*/*/*")
		started := time.Now()
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(time.Since(started)).To(BeNumerically("<", 500*time.Millisecond))
		Expect(marker).NotTo(BeAnExistingFile())
		Expect(heldCarrier()).To(Equal("bash-denied-path"))
	})

	It("holds a glob that matches more than 256 entries", func() {
		for index := range 300 {
			name := filepath.Join(workspace, fmt.Sprintf("f%03d.txt", index))
			Expect(os.WriteFile(name, nil, 0o600)).To(Succeed())
		}
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		setCommand("req-1", "ls f*")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(marker).NotTo(BeAnExistingFile())
		Expect(heldCarrier()).To(Equal("bash-denied-path"))
	})

	It("classifies a bounded glob that reaches no credential", func() {
		for index := range 3 {
			name := filepath.Join(workspace, fmt.Sprintf("f%d.txt", index))
			Expect(os.WriteFile(name, nil, 0o600)).To(Succeed())
		}
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		setCommand("req-1", "ls f*")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(1))
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}))
	})

	It("caches the guard verdict per item and command for the hold interval", func() {
		secret := filepath.Join(workspace, "server.pem")
		Expect(os.WriteFile(secret, nil, 0o600)).To(Succeed())
		job := newJob(writeFakeClassifier(dir, marker,
			`cat >/dev/null; echo '{"tier":"allowlist"}'`))
		setCommand("req-1", "cat server.p*")
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(heldCarrier()).To(Equal("bash-denied-path"))

		// The glob would now match nothing; a re-run guard would pass it on.
		Expect(os.Remove(secret)).To(Succeed())
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(marker).NotTo(BeAnExistingFile())
		Expect(wrapper.answered).To(BeEmpty())

		clock.SetNow(
			clock.Now().Add(libtime.Duration(pkg.RoutineGateHoldRepeatInterval + time.Second)),
		)
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(1))
	})

	It("retries a tier-error after at most ten seconds, not the hold interval", func() {
		job := newJob(writeFakeClassifier(dir, marker, `cat >/dev/null; exit 3`))
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(1))
		clock.SetNow(clock.Now().Add(libtime.Duration(11 * time.Second)))
		Expect(job.SettleOnce(ctx)).To(Succeed())
		Expect(markerLines(marker)).To(Equal(2))
	})
})

var _ = Describe("default routine policy", func() {
	var (
		ctx       context.Context
		dir       string
		workspace string
		marker    string
		argvFile  string
		store     *mocks.AttentionStore
		wrapper   *fakeWrapper
		sessions  *fakeSessions
		clock     libtime.CurrentDateTime
	)

	// writeDefaultClassifier installs a fake claude-wrapper at path: it records
	// its argv, drains stdin, appends one line to marker and answers tier.
	writeDefaultClassifier := func(tier string) string {
		path := filepath.Join(dir, "claude-wrapper")
		content := fmt.Sprintf(
			"#!/bin/sh\nprintf '%%s\\n' \"$0\" \"$@\" > '%s'\ncat >/dev/null\n"+
				"echo run >> '%s'\necho '{\"tier\":\"%s\"}'\n",
			argvFile, marker, tier,
		)
		Expect(os.WriteFile(path, []byte(content), 0o755)).To(Succeed())
		return path
	}
	settle := func(policy pkg.RoutinePolicy) {
		job := pkg.NewRoutineGateSettleJob(store, wrapper, policy, sessions, time.Hour, clock)
		Expect(job.SettleOnce(ctx)).To(Succeed())
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir = GinkgoT().TempDir()
		workspace = GinkgoT().TempDir()
		marker = filepath.Join(GinkgoT().TempDir(), "runs")
		argvFile = filepath.Join(dir, "argv")
		store = &mocks.AttentionStore{}
		store.RecordAttemptWithReasonReturns(&pkg.DeliveryAttempt{}, nil)
		store.ReadReturns(pkg.Items{permissionItem("item-1")}, nil)
		wrapper = &fakeWrapper{
			state:   pkg.WrapperProbeOK,
			verdict: pkg.DeliveryOK,
			session: &pkg.WrapperSession{Question: &pkg.WrapperQuestion{
				RequestID: "req-1",
				Raw:       bashQuestion("req-1", "ls -la"),
			}},
		}
		sessions = &fakeSessions{
			entry: pkg.SessionEntry{PID: os.Getpid(), Entrypoint: "sdk-cli", CWD: workspace},
			has:   true,
		}
		clock = libtime.NewCurrentDateTime()
	})

	// AC9
	It("resolves an empty setting to the claude-wrapper binary", func() {
		if _, err := os.Stat(pkg.RoutineBashClassifierDefault); err != nil {
			Skip("claude-wrapper is not installed at " + pkg.RoutineBashClassifierDefault)
		}
		Expect(pkg.ResolveRoutineBashClassifier("")).To(Equal(pkg.RoutineBashClassifierDefault))
	})

	It("disables the Bash rule with one startup warning when the classifier is missing", func() {
		var policy pkg.RoutinePolicy
		output := captureGlog(func() {
			policy = pkg.NewDefaultRoutinePolicy(
				filepath.Join(dir, "missing", "claude-wrapper"),
			)
		})
		Expect(strings.Count(output, "action=routine_bash_classifier_disabled")).To(Equal(1))
		settle(policy)
		Expect(wrapper.answered).To(BeEmpty())
		_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(carrier).To(Equal("no-routine-rule"))
		Expect(outcome).To(Equal(pkg.HeldOutcome))
	})

	It("keeps the Read rule when the Bash rule is disabled", func() {
		target := filepath.Join(workspace, "a.go")
		Expect(os.WriteFile(target, []byte("package a\n"), 0o600)).To(Succeed())
		raw, err := json.Marshal(map[string]any{
			"tool_name": "Read",
			"input":     map[string]any{"file_path": target},
		})
		Expect(err).NotTo(HaveOccurred())
		wrapper.session.Question.Raw = raw
		settle(pkg.NewDefaultRoutinePolicy(filepath.Join(dir, "missing", "claude-wrapper")))
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}))
	})

	It("answers an allowlist Bash gate through claude-wrapper permission-tier", func() {
		classifier := writeDefaultClassifier("allowlist")
		settle(pkg.NewDefaultRoutinePolicy(classifier))
		Expect(markerLines(marker)).To(Equal(1))
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}))
		_, _, _, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
		argv, err := os.ReadFile(argvFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(argv)).To(Equal(
			classifier + "\npermission-tier\n--tool\nBash\n--input\n-\n",
		))
	})

	// SC4 regression guard: an item-carrying gate in the wrapper's own FLAT
	// question shape must be decided by its tier. The defect this covers is
	// every such gate being refused as `no-routine-rule` because the policy
	// parsed an `input.arguments` nesting no producer sends — the classifier
	// was never consulted, so the item-aware path was unreachable.
	It("decides an item-carrying Bash gate by its tier, never as no-routine-rule", func() {
		classifier := writeDefaultClassifier("allowlist")
		settle(pkg.NewDefaultRoutinePolicy(classifier))
		// A delivered gate records the watcher carrier; a fall-through records
		// `no-routine-rule` and holds. Only the tier path can answer `allow`.
		_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(carrier).NotTo(Equal("no-routine-rule"))
		Expect(outcome).To(Equal(pkg.DeliveredOutcome))
		Expect(wrapper.answered).To(Equal([]string{bashSessionID + ":allow"}))
		// Ties the verdict to the classifier actually running, not to a rule
		// stamped by some other path.
		Expect(markerLines(marker)).To(Equal(1))
	})

	// Positive control for the guard above: the tier path still returns a tier,
	// and a non-allowlist tier is still held — so the assertion cannot pass by
	// the rule being renamed, nor by the policy allowing everything.
	It("returns a tier for a routine Bash call and holds a non-allowlist one", func() {
		classifier := writeDefaultClassifier("manager")
		settle(pkg.NewDefaultRoutinePolicy(classifier))
		Expect(markerLines(marker)).To(Equal(1))
		Expect(wrapper.answered).To(BeEmpty())
		_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
		Expect(carrier).To(Equal("tier-manager"))
		Expect(outcome).To(Equal(pkg.HeldOutcome))
	})

	// AC5
	DescribeTable("rolls back to today's record without starting a process",
		func(setting func() string) {
			writeDefaultClassifier("allowlist")
			settle(pkg.NewDefaultRoutinePolicy(setting()))
			Expect(marker).NotTo(BeAnExistingFile())
			Expect(wrapper.answered).To(BeEmpty())
			Expect(store.RecordAttemptWithReasonCallCount()).To(Equal(1))
			_, _, carrier, outcome, _, _ := store.RecordAttemptWithReasonArgsForCall(0)
			Expect(carrier).To(Equal("no-routine-rule"))
			Expect(outcome).To(Equal(pkg.HeldOutcome))
		},
		Entry("off", func() string { return pkg.RoutineBashClassifierOff }),
		Entry("a path that does not exist", func() string {
			return filepath.Join(dir, "missing", "claude-wrapper")
		}),
	)
})

// processDead reports whether pid no longer runs. A killed orphan stays a zombie
// when PID 1 does not reap it (a container without an init), and signal 0 still
// succeeds on a zombie, so on Linux its state is read too.
func processDead(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return true
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, state, found := strings.Cut(string(stat), ") ")
	return found && strings.HasPrefix(state, "Z")
}
