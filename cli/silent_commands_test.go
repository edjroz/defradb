// Copyright 2026 Democratized Data Foundation
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.txt.
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0, included in the file
// licenses/APL.txt.

package cli

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

// silentCommandFiles enumerates CLI command source files whose RunE
// returns successfully without writing anything to stdout — the
// anti-pattern reported in GH issue #4769. The test below pins this
// state: when a command is fixed to emit a confirmation message, the
// test fails on that file and the author must remove it from the
// list (and ideally close out the corresponding bit of #4769).
var silentCommandFiles = []string{
	"p2p_collection_add.go",
	"p2p_collection_delete.go",
	"p2p_collection_sync_branchable.go",
	"p2p_collection_sync_versions.go",
	"p2p_connect.go",
	"p2p_document_add.go",
	"p2p_document_delete.go",
	"p2p_document_sync.go",
	"p2p_replicator_add.go",
	"p2p_replicator_delete.go",
	"collection_delete.go",
	"collection_patch.go",
	"collection_set_active.go",
	"collection_truncate.go",
	"document_add.go",
	"index_delete.go",
	"encrypted_index_delete.go",
	"view_refresh.go",
	"backup_export.go",
	"backup_import.go",
	"keyring_add.go",
	"keyring_new.go",
	"tx_commit.go",
	"tx_discard.go",
	"purge.go",
}

var stdoutWritePattern = regexp.MustCompile(
	`cmd\.Print|cmd\.OutOrStdout|writeJSON\(|fmt\.Fprint\w*\(\s*cmd\.`,
)

func TestSilentCommands_ProduceNoSuccessOutput(t *testing.T) {
	for _, file := range silentCommandFiles {
		t.Run(file, func(t *testing.T) {
			data, err := os.ReadFile(file)
			require.NoError(t, err)

			if stdoutWritePattern.MatchString(string(data)) {
				t.Fatalf(
					"%s now writes to stdout; if this is the GH #4769 fix, "+
						"remove %s from silentCommandFiles in silent_commands_test.go",
					file, file,
				)
			}
		})
	}
}
