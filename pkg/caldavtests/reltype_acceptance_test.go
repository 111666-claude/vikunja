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

package caldavtests

import (
	"strings"
	"testing"

	"code.vikunja.io/api/pkg/db"
	"code.vikunja.io/api/pkg/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests pin the CalDAV RELTYPE contract from issue #4504:
// only PARENT, CHILD and a missing RELTYPE map to stored parent/child
// relations. Explicit unknown values (SIBLING, X-* extensions, ...) are
// ignored on import and update, never downgraded to a parent link, never
// accumulate on repeated PUT, and never delete a pre-existing valid relation.
// Export only ever renders relations that are actually stored.

const relTypeAcceptProject = "/dav/projects/36"

func relTypeTaskIDByUID(t *testing.T, uid string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	task := &models.Task{}
	has, err := s.Where("uid = ?", uid).Get(task)
	require.NoError(t, err)
	require.Truef(t, has, "expected a stored task with UID %q", uid)
	return task.ID
}

func relTypeRelationRowCount(t *testing.T, taskID, otherTaskID int64, kind models.RelationKind) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.
		Where("task_id = ? AND other_task_id = ? AND relation_kind = ?", taskID, otherTaskID, kind).
		Count(&models.TaskRelation{})
	require.NoError(t, err)
	return count
}

func relTypeTaskCountByUID(t *testing.T, uid string) int64 {
	t.Helper()
	s := db.NewSession()
	defer s.Close()
	count, err := s.Where("uid = ?", uid).Count(&models.Task{})
	require.NoError(t, err)
	return count
}

func TestRelTypeUnsupportedAcceptance(t *testing.T) {
	t.Run("SIBLING on import creates no parent relation and exports nothing", func(t *testing.T) {
		e := setupTestEnv(t)

		targetUID := "acc428-sib-target"
		target := NewVTodo(targetUID, "Sibling Target").Build()
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+targetUID+".ics", target)
		require.Equal(t, 201, rec.Code)

		aUID := "acc428-sib-a"
		a := NewVTodo(aUID, "Sibling A").
			ExtraProp("RELATED-TO;RELTYPE=SIBLING:" + targetUID).
			Build()
		rec = caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", a)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		bodyA := rec.Body.String()
		assert.Contains(t, bodyA, "SUMMARY:Sibling A")
		assert.NotContains(t, bodyA, "RELATED-TO", "SIBLING must not be exported as a relation")
		assert.NotContains(t, bodyA, targetUID)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+targetUID+".ics")
		bodyTarget := rec.Body.String()
		assert.NotContains(t, bodyTarget, "RELATED-TO", "no inverse parent/child relation may be fabricated")
		assert.NotContains(t, bodyTarget, aUID)

		aID := relTypeTaskIDByUID(t, aUID)
		targetID := relTypeTaskIDByUID(t, targetUID)
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, aID, targetID, models.RelationKindParenttask))
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, targetID, aID, models.RelationKindSubtask))
	})

	t.Run("X- custom RELTYPE is ignored and mints no placeholder", func(t *testing.T) {
		e := setupTestEnv(t)

		targetUID := "acc428-x-target"
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+targetUID+".ics",
			NewVTodo(targetUID, "X Target").Build())
		require.Equal(t, 201, rec.Code)

		aUID := "acc428-x-a"
		a := NewVTodo(aUID, "X Custom A").
			ExtraProp("RELATED-TO;RELTYPE=X-ACME-PEER:" + targetUID).
			Build()
		rec = caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", a)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		assert.NotContains(t, rec.Body.String(), "RELATED-TO")
		assert.NotContains(t, rec.Body.String(), targetUID)

		// An unknown X- RELTYPE pointing at a UID that does not exist must not
		// create a DUMMY placeholder task or any relation.
		ghostUID := "acc428-x-ghost"
		ghostA := NewVTodo("acc428-x-ghost-a", "X Ghost A").
			ExtraProp("RELATED-TO;RELTYPE=X-WEIRD-LINK:" + ghostUID).
			Build()
		rec = caldavPUT(t, e, relTypeAcceptProject+"/acc428-x-ghost-a.ics", ghostA)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/acc428-x-ghost-a.ics")
		assert.NotContains(t, rec.Body.String(), "RELATED-TO")
		assert.Equal(t, int64(0), relTypeTaskCountByUID(t, ghostUID),
			"unsupported RELTYPE must not mint a placeholder task")

		ghostAID := relTypeTaskIDByUID(t, "acc428-x-ghost-a")
		s := db.NewSession()
		defer s.Close()
		dummyCount, err := s.Where("title = ?", "DUMMY-UID-"+ghostUID).Count(&models.Task{})
		require.NoError(t, err)
		assert.Equal(t, int64(0), dummyCount)
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, ghostAID, ghostAID, models.RelationKindParenttask))
	})

	t.Run("missing RELTYPE is handled as a parent link", func(t *testing.T) {
		e := setupTestEnv(t)

		parentUID := "acc428-default-parent"
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+parentUID+".ics",
			NewVTodo(parentUID, "Default Parent").Build())
		require.Equal(t, 201, rec.Code)

		childUID := "acc428-default-child"
		child := NewVTodo(childUID, "Default Child").
			ExtraProp("RELATED-TO:" + parentUID).
			Build()
		rec = caldavPUT(t, e, relTypeAcceptProject+"/"+childUID+".ics", child)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+childUID+".ics")
		assert.Contains(t, rec.Body.String(), "RELATED-TO;RELTYPE=PARENT:"+parentUID)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+parentUID+".ics")
		assert.Contains(t, rec.Body.String(), "RELATED-TO;RELTYPE=CHILD:"+childUID)

		childID := relTypeTaskIDByUID(t, childUID)
		parentID := relTypeTaskIDByUID(t, parentUID)
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, childID, parentID, models.RelationKindParenttask))
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, parentID, childID, models.RelationKindSubtask))
	})

	t.Run("lowercase RELTYPE values are accepted case-insensitively", func(t *testing.T) {
		e := setupTestEnv(t)

		// The referenced task is the child; the declaring task is its parent.
		childUID := "acc428-case-child"
		parentUID := "acc428-case-parent"
		require.Equal(t, 201, caldavPUT(t, e, relTypeAcceptProject+"/"+childUID+".ics",
			NewVTodo(childUID, "Case Child").Build()).Code)

		// Lowercase value must match RELTYPE=CHILD (parameter values are
		// case-insensitive per RFC 5545) and be canonicalised on export.
		parent := NewVTodo(parentUID, "Case Parent").
			ExtraProp("RELATED-TO;RELTYPE=child:" + childUID).
			Build()
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+parentUID+".ics", parent)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+parentUID+".ics")
		assert.Contains(t, rec.Body.String(), "RELATED-TO;RELTYPE=CHILD:"+childUID,
			"lowercase RELTYPE=child must map to the subtask relation and export canonically")

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+childUID+".ics")
		assert.Contains(t, rec.Body.String(), "RELATED-TO;RELTYPE=PARENT:"+parentUID,
			"the inverse parent relation must be created on the referenced child")
	})

	t.Run("valid PARENT then SIBLING-only update keeps the valid relation and never accumulates", func(t *testing.T) {
		e := setupTestEnv(t)

		parentUID := "acc428-seq-parent"
		otherUID := "acc428-seq-other"
		aUID := "acc428-seq-a"

		require.Equal(t, 201, caldavPUT(t, e, relTypeAcceptProject+"/"+parentUID+".ics",
			NewVTodo(parentUID, "Seq Parent").Build()).Code)
		require.Equal(t, 201, caldavPUT(t, e, relTypeAcceptProject+"/"+otherUID+".ics",
			NewVTodo(otherUID, "Seq Other Sibling Target").Build()).Code)

		validDoc := NewVTodo(aUID, "Seq A").
			RelatedToParent(parentUID).
			Build()
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", validDoc)
		require.Equal(t, 201, rec.Code)

		aID := relTypeTaskIDByUID(t, aUID)
		parentID := relTypeTaskIDByUID(t, parentUID)
		otherID := relTypeTaskIDByUID(t, otherUID)

		assert.Equal(t, int64(1), relTypeRelationRowCount(t, aID, parentID, models.RelationKindParenttask))
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, parentID, aID, models.RelationKindSubtask))

		// Repeated identical PUTs must be idempotent: no duplicate rows and a
		// single exported RELATED-TO line.
		for range 3 {
			rec = caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", validDoc)
			require.Equal(t, 201, rec.Code)
		}
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, aID, parentID, models.RelationKindParenttask))
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, parentID, aID, models.RelationKindSubtask))

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		bodyA := rec.Body.String()
		assert.Equal(t, 1, strings.Count(bodyA, "RELATED-TO;RELTYPE=PARENT:"+parentUID),
			"repeated PUT must not duplicate the exported parent relation")

		// The client's next edit only carries the unsupported SIBLING link
		// (plus a title change, like a normal sync edit).
		unknownDoc := NewVTodo(aUID, "Seq A Renamed").
			ExtraProp("RELATED-TO;RELTYPE=SIBLING:" + otherUID).
			Build()
		for range 2 {
			rec = caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", unknownDoc)
			require.Equal(t, 201, rec.Code)
		}

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		bodyA = rec.Body.String()
		assert.Contains(t, bodyA, "SUMMARY:Seq A Renamed", "non-relation fields still update")
		assert.Contains(t, bodyA, "RELATED-TO;RELTYPE=PARENT:"+parentUID,
			"the task's original valid parent relation must survive an unknown-RELTYPE update")
		assert.NotContains(t, bodyA, otherUID, "SIBLING target must never be stored or exported")
		assert.Equal(t, 1, strings.Count(bodyA, "RELATED-TO"),
			"the only exported relation must be the preserved parent link")

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+parentUID+".ics")
		bodyParent := rec.Body.String()
		assert.Contains(t, bodyParent, "RELATED-TO;RELTYPE=CHILD:"+aUID,
			"the inverse child relation on the parent must survive")
		assert.NotContains(t, bodyParent, otherUID)

		// The unrelated task must not have gained any relation either.
		rec = caldavGET(t, e, relTypeAcceptProject+"/"+otherUID+".ics")
		assert.NotContains(t, rec.Body.String(), "RELATED-TO")

		// Database invariants: the valid hierarchy is exactly one edge each
		// direction; no relation to the SIBLING target exists in either direction.
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, aID, parentID, models.RelationKindParenttask))
		assert.Equal(t, int64(1), relTypeRelationRowCount(t, parentID, aID, models.RelationKindSubtask))
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, aID, otherID, models.RelationKindParenttask))
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, aID, otherID, models.RelationKindSubtask))
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, otherID, aID, models.RelationKindSubtask))
		assert.Equal(t, int64(0), relTypeRelationRowCount(t, otherID, aID, models.RelationKindParenttask))
	})

	t.Run("supported and unknown RELTYPE values in one PUT keep only the supported ones", func(t *testing.T) {
		e := setupTestEnv(t)

		parentUID := "acc428-mix-parent"
		sibUID := "acc428-mix-sib"
		aUID := "acc428-mix-a"

		caldavPUT(t, e, relTypeAcceptProject+"/"+parentUID+".ics",
			NewVTodo(parentUID, "Mix Parent").Build())
		caldavPUT(t, e, relTypeAcceptProject+"/"+sibUID+".ics",
			NewVTodo(sibUID, "Mix Sibling").Build())

		doc := NewVTodo(aUID, "Mix A").
			RelatedToParent(parentUID).
			ExtraProp("RELATED-TO;RELTYPE=SIBLING:" + sibUID).
			ExtraProp("RELATED-TO;RELTYPE=X-CUSTOM:" + sibUID).
			Build()
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", doc)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		body := rec.Body.String()
		assert.Contains(t, body, "RELATED-TO;RELTYPE=PARENT:"+parentUID)
		assert.NotContains(t, body, sibUID)
		assert.Equal(t, 1, strings.Count(body, "RELATED-TO"))

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+parentUID+".ics")
		assert.Contains(t, rec.Body.String(), "RELATED-TO;RELTYPE=CHILD:"+aUID)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+sibUID+".ics")
		assert.NotContains(t, rec.Body.String(), "RELATED-TO")
	})

	t.Run("unknown RELTYPE update does not replace an explicit CHILD relation", func(t *testing.T) {
		e := setupTestEnv(t)

		childUID := "acc428-childrel-child"
		aUID := "acc428-childrel-parent"
		ghostUID := "acc428-childrel-ghost"

		require.Equal(t, 201, caldavPUT(t, e, relTypeAcceptProject+"/"+childUID+".ics",
			NewVTodo(childUID, "Child Rel Child").Build()).Code)

		// A declares an explicit CHILD link to the existing child task.
		doc := NewVTodo(aUID, "Child Rel Parent").
			RelatedToChild(childUID).
			Build()
		rec := caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", doc)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		assert.Contains(t, rec.Body.String(), "RELATED-TO;RELTYPE=CHILD:"+childUID)

		// A later edit carries only an unknown RELTYPE to another UID.
		unknownDoc := NewVTodo(aUID, "Child Rel Parent Edited").
			ExtraProp("RELATED-TO;RELTYPE=SIBLING:" + ghostUID).
			Build()
		rec = caldavPUT(t, e, relTypeAcceptProject+"/"+aUID+".ics", unknownDoc)
		require.Equal(t, 201, rec.Code)

		rec = caldavGET(t, e, relTypeAcceptProject+"/"+aUID+".ics")
		body := rec.Body.String()
		assert.Contains(t, body, "SUMMARY:Child Rel Parent Edited")
		assert.Contains(t, body, "RELATED-TO;RELTYPE=CHILD:"+childUID,
			"the explicit valid CHILD relation must survive an unknown-RELTYPE update")
		assert.NotContains(t, body, ghostUID)
		assert.Equal(t, 1, strings.Count(body, "RELATED-TO"))
	})
}
