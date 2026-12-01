// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package attnlog_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("superseded question notice", func() {
	var stateDir string

	BeforeEach(func() {
		stateDir = GinkgoT().TempDir()
	})

	openQuestion := func(itemID, detail string) {
		Expect(os.WriteFile(
			filepath.Join(stateDir, "s1.open.json"),
			[]byte(fmt.Sprintf(
				`{"item_id":%q,"session_id":"s1","kind":"question","detail":%q,`+
					`"cleared_by":{"event":"Stop"}}`,
				itemID, detail,
			)),
			0o600,
		)).To(Succeed())
	}

	It("names the superseding card and leaves a notice for an unanswered question", func() {
		openQuestion("q1", "Which probe mode?")
		Expect(handle(gateApp(stateDir),
			`{"session_id":"s1","hook_event_name":"PermissionRequest",`+
				`"tool_name":"Read","tool_input":{"file_path":"/tmp/a"}}`)).To(BeNil())

		lines := readEventLines(filepath.Join(stateDir, "s1.events.jsonl"))
		Expect(lines).To(HaveLen(2))
		Expect(lines[0]["closed_by"]).To(Equal("SupersededByNewItem"))
		Expect(lines[0]["answerer_kind"]).To(Equal("no_answerer"))
		Expect(lines[0]["superseded_by"]).To(Equal(lines[1]["item_id"]))

		notice := readJSONFile(filepath.Join(stateDir, "s1.superseded.json"))
		Expect(notice["item_id"]).To(Equal("q1"))
		Expect(notice["superseded_by"]).To(Equal(lines[1]["item_id"]))
		Expect(notice["detail"]).To(Equal("Which probe mode?"))
	})

	It("surfaces the notice on the next hook event and clears it", func() {
		openQuestion("q1", "Which probe mode?")
		Expect(handle(gateApp(stateDir),
			`{"session_id":"s1","hook_event_name":"PermissionRequest",`+
				`"tool_name":"Read","tool_input":{"file_path":"/tmp/a"}}`)).To(BeNil())

		var inbox bytes.Buffer
		app := gateApp(stateDir)
		app.Err = &inbox
		Expect(handle(app,
			`{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"Read",`+
				`"tool_input":{"file_path":"/tmp/a"}}`)).To(BeNil())

		Expect(inbox.String()).To(ContainSubstring("q1"))
		Expect(inbox.String()).To(ContainSubstring("superseded"))
		_, err := os.Stat(filepath.Join(stateDir, "s1.superseded.json"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("does not leave a notice for a superseded permission card", func() {
		Expect(os.WriteFile(
			filepath.Join(stateDir, "s1.open.json"),
			[]byte(`{"item_id":"p1","session_id":"s1","kind":"permission",`+
				`"cleared_by":{"event":"Stop"}}`),
			0o600,
		)).To(Succeed())
		Expect(handle(gateApp(stateDir),
			`{"session_id":"s1","hook_event_name":"PermissionRequest",`+
				`"tool_name":"Read","tool_input":{"file_path":"/tmp/a"}}`)).To(BeNil())

		_, err := os.Stat(filepath.Join(stateDir, "s1.superseded.json"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})

	It("does not leave a notice for a question card that was answered", func() {
		openQuestion("q1", "Which probe mode?")
		Expect(os.WriteFile(
			filepath.Join(stateDir, "s1.answer.json"),
			[]byte(fmt.Sprintf(
				`{"session_id":"m1","kind":"manager","ts":%v}`, frozenNow)),
			0o600,
		)).To(Succeed())
		Expect(handle(gateApp(stateDir),
			`{"session_id":"s1","hook_event_name":"PermissionRequest",`+
				`"tool_name":"Read","tool_input":{"file_path":"/tmp/a"}}`)).To(BeNil())

		_, err := os.Stat(filepath.Join(stateDir, "s1.superseded.json"))
		Expect(os.IsNotExist(err)).To(BeTrue())
	})
})
