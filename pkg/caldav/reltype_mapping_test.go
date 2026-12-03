// Vikunja is a to-do list application to facilitate your life.
// Copyright 2018-present Vikunja and contributors. All rights reserved.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package caldav

import (
	"testing"

	"code.vikunja.io/api/pkg/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelatedToRelationKind(t *testing.T) {
	tests := []struct {
		name     string
		params   []string
		wantKind models.RelationKind
		wantOK   bool
	}{
		{name: "missing RELTYPE defaults to parent", params: nil, wantKind: models.RelationKindParenttask, wantOK: true},
		{name: "empty parameter slice defaults to parent", params: []string{}, wantKind: models.RelationKindParenttask, wantOK: true},
		{name: "PARENT", params: []string{"PARENT"}, wantKind: models.RelationKindParenttask, wantOK: true},
		{name: "lowercase parent is case-insensitive", params: []string{"parent"}, wantKind: models.RelationKindParenttask, wantOK: true},
		{name: "mixed case PaReNt", params: []string{"PaReNt"}, wantKind: models.RelationKindParenttask, wantOK: true},
		{name: "CHILD", params: []string{"CHILD"}, wantKind: models.RelationKindSubtask, wantOK: true},
		{name: "lowercase child is case-insensitive", params: []string{"child"}, wantKind: models.RelationKindSubtask, wantOK: true},
		{name: "SIBLING is unsupported", params: []string{"SIBLING"}, wantOK: false},
		{name: "lowercase sibling is unsupported", params: []string{"sibling"}, wantOK: false},
		{name: "RFC 9253 DEPENDS-ON is unsupported", params: []string{"DEPENDS-ON"}, wantOK: false},
		{name: "RFC 9253 FINISHTOSTART is unsupported", params: []string{"FINISHTOSTART"}, wantOK: false},
		{name: "X- custom value is unsupported", params: []string{"X-ACME-SIBLING"}, wantOK: false},
		{name: "empty explicit value is unsupported", params: []string{""}, wantOK: false},
		{name: "multiple parameter values are malformed", params: []string{"PARENT", "CHILD"}, wantOK: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, ok := relatedToRelationKind(tt.params)
			assert.Equal(t, tt.wantOK, ok)
			if ok {
				assert.Equal(t, tt.wantKind, kind)
			}
		})
	}
}

// vtodoWithRelatedLines wraps raw RELATED-TO property lines in a minimal VTODO.
func vtodoWithRelatedLines(relatedLines ...string) string {
	out := `BEGIN:VCALENDAR
VERSION:2.0
PRODID:-//Test//Test//EN
BEGIN:VTODO
UID:acc428-parse
DTSTAMP:20260101T000000Z
SUMMARY:RELType parse task
`
	for _, line := range relatedLines {
		out += line + "\n"
	}
	out += `END:VTODO
END:VCALENDAR`
	return out
}

func TestParseTaskFromVTODO_RelatedToRelType(t *testing.T) {
	t.Run("SIBLING is ignored instead of stored as parent", func(t *testing.T) {
		task, props, err := ParseTaskFromVTODO(vtodoWithRelatedLines(`RELATED-TO;RELTYPE=SIBLING:acc428-sibling`))
		require.NoError(t, err)
		require.NotNil(t, task)
		assert.True(t, props.Title)
		assert.Empty(t, task.RelatedTasks)
	})

	t.Run("X- custom RELTYPE is ignored", func(t *testing.T) {
		task, _, err := ParseTaskFromVTODO(vtodoWithRelatedLines(`RELATED-TO;RELTYPE=X-MY-CUSTOM:acc428-x`))
		require.NoError(t, err)
		assert.Empty(t, task.RelatedTasks)
	})

	t.Run("missing RELTYPE maps to parenttask", func(t *testing.T) {
		task, _, err := ParseTaskFromVTODO(vtodoWithRelatedLines(`RELATED-TO:acc428-parent`))
		require.NoError(t, err)
		require.Contains(t, task.RelatedTasks, models.RelationKindParenttask)
		require.Len(t, task.RelatedTasks[models.RelationKindParenttask], 1)
		assert.Equal(t, "acc428-parent", task.RelatedTasks[models.RelationKindParenttask][0].UID)
		assert.NotContains(t, task.RelatedTasks, models.RelationKindSubtask)
	})

	t.Run("lowercase RELTYPE=child maps to subtask", func(t *testing.T) {
		task, _, err := ParseTaskFromVTODO(vtodoWithRelatedLines(`RELATED-TO;RELTYPE=child:acc428-child`))
		require.NoError(t, err)
		require.Contains(t, task.RelatedTasks, models.RelationKindSubtask)
		assert.Equal(t, "acc428-child", task.RelatedTasks[models.RelationKindSubtask][0].UID)
	})

	t.Run("supported and unsupported values in one VTODO keep only supported", func(t *testing.T) {
		task, _, err := ParseTaskFromVTODO(vtodoWithRelatedLines(
			`RELATED-TO;RELTYPE=PARENT:acc428-parent`,
			`RELATED-TO;RELTYPE=SIBLING:acc428-sibling`,
			`RELATED-TO;RELTYPE=X-FOO:acc428-x`,
			`RELATED-TO;RELTYPE=CHILD:acc428-child`,
		))
		require.NoError(t, err)
		assert.Len(t, task.RelatedTasks[models.RelationKindParenttask], 1)
		assert.Equal(t, "acc428-parent", task.RelatedTasks[models.RelationKindParenttask][0].UID)
		assert.Len(t, task.RelatedTasks[models.RelationKindSubtask], 1)
		assert.Equal(t, "acc428-child", task.RelatedTasks[models.RelationKindSubtask][0].UID)
	})
}
