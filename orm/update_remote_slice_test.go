package orm

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/muidea/magicOrm/internal/database/codec"
	"github.com/muidea/magicOrm/models"
	"github.com/muidea/magicOrm/provider"
	"github.com/muidea/magicOrm/provider/remote"
)

func TestUpdateRunnerRemoteSliceRelation(t *testing.T) {
	remoteProvider := provider.NewRemoteProvider("tenant", nil)
	registerMinimalRelationModels(t, remoteProvider)
	modelCodec := codec.New(remoteProvider, "tenant")

	buildParentModel := func(withChildren bool, childIDs ...int64) *remote.Object {
		fields := []*remote.FieldValue{
			{Name: "id", Value: int64(1), Assigned: true},
		}
		if withChildren {
			values := make([]*remote.ObjectValue, 0, len(childIDs))
			for _, childID := range childIDs {
				values = append(values, &remote.ObjectValue{
					Name:    "child",
					PkgPath: "/bench",
					Fields: []*remote.FieldValue{
						{Name: "id", Value: childID, Assigned: true},
					},
				})
			}
			fields = append(fields, &remote.FieldValue{
				Name:     "children",
				Assigned: true,
				Value: &remote.SliceObjectValue{
					Name:    "child",
					PkgPath: "/bench",
					Values:  values,
				},
			})
		}

		parentValue := &remote.ObjectValue{
			Name:    "parent",
			PkgPath: "/bench",
			Fields:  fields,
		}
		parentModel, err := remoteProvider.GetEntityModel(parentValue, true)
		if err != nil {
			t.Fatalf("GetEntityModel(parentValue) failed: %v", err)
		}
		parentObj, ok := parentModel.(*remote.Object)
		if !ok {
			t.Fatalf("expected *remote.Object, got %T", parentModel)
		}
		return parentObj
	}

	parentStoredResponse := fakeQueryResponse{
		match: func(sql string, args []any) bool {
			return strings.Contains(sql, "tenant_Parent") &&
				!strings.Contains(sql, "tenant_ParentChildren") &&
				!strings.Contains(sql, "tenant_ParentStatus") &&
				len(args) == 1 && reflect.DeepEqual(args, []any{int64(1)})
		},
		rows: [][]any{{int64(1), "parent-1"}},
	}

	t.Run("replaces existing slice links by deleting removed and inserting added", func(t *testing.T) {
		parentObj := buildParentModel(true, 2, 3)
		if !models.IsAssignedField(parentObj.GetField("children")) {
			t.Fatal("expected children field to be assigned when replacing slice links")
		}
		executor := &fakeExecutor{
			responses: []fakeQueryResponse{
				{
					match: func(sql string, args []any) bool {
						return strings.Contains(sql, "tenant_ParentChildren") &&
							len(args) == 1 && reflect.DeepEqual(args, []any{int64(1)})
					},
					rows: [][]any{{int64(1)}, {int64(2)}},
				},
				parentStoredResponse,
				{
					match: func(sql string, args []any) bool {
						return strings.Contains(sql, "tenant_ParentStatus")
					},
					rows: [][]any{},
				},
				{
					match: func(sql string, args []any) bool {
						return strings.Contains(sql, "tenant_ParentChildren")
					},
					rows: [][]any{},
				},
			},
			insertIDs: []any{int64(101)},
		}

		runner := newUpdateRunner(context.Background(), parentObj, executor, remoteProvider, modelCodec)
		if _, err := runner.Update(); err != nil {
			t.Fatalf("updateRunner.Update(replace slice) failed: %v", err)
		}

		var deleteCalls, insertCalls []fakeExecCall
		for _, call := range executor.execCalls {
			if call.kind == "exec" && strings.Contains(call.sql, "DELETE FROM") && strings.Contains(call.sql, "tenant_ParentChildren") {
				deleteCalls = append(deleteCalls, call)
			}
			if call.kind == "insert" && strings.Contains(call.sql, "tenant_ParentChildren") {
				insertCalls = append(insertCalls, call)
			}
		}
		if len(deleteCalls) != 1 || !reflect.DeepEqual(deleteCalls[0].args, []any{int64(1), int64(1)}) {
			t.Fatalf("expected single delete for right=1 on left=1, got %#v (all calls: %#v)", deleteCalls, executor.execCalls)
		}
		if len(insertCalls) != 1 || !reflect.DeepEqual(insertCalls[0].args, []any{int64(1), int64(3)}) {
			t.Fatalf("expected single insert for (1, 3), got %#v (all calls: %#v)", insertCalls, executor.execCalls)
		}
	})

	t.Run("clears existing slice links when assigned empty SliceObjectValue", func(t *testing.T) {
		parentObj := buildParentModel(true)
		if !models.IsAssignedField(parentObj.GetField("children")) {
			t.Fatal("expected children field to be assigned for empty SliceObjectValue clear")
		}
		executor := &fakeExecutor{
			responses: []fakeQueryResponse{
				{
					match: func(sql string, args []any) bool {
						return strings.Contains(sql, "tenant_ParentChildren") &&
							len(args) == 1 && reflect.DeepEqual(args, []any{int64(1)})
					},
					rows: [][]any{{int64(2)}, {int64(3)}},
				},
				parentStoredResponse,
				{
					match: func(sql string, args []any) bool {
						return strings.Contains(sql, "tenant_ParentStatus")
					},
					rows: [][]any{},
				},
				{
					match: func(sql string, args []any) bool {
						return strings.Contains(sql, "tenant_ParentChildren")
					},
					rows: [][]any{},
				},
			},
		}

		runner := newUpdateRunner(context.Background(), parentObj, executor, remoteProvider, modelCodec)
		if _, err := runner.Update(); err != nil {
			t.Fatalf("updateRunner.Update(empty slice clear) failed: %v", err)
		}

		var deleteCalls, insertCalls []fakeExecCall
		for _, call := range executor.execCalls {
			if call.kind == "exec" && strings.Contains(call.sql, "DELETE FROM") && strings.Contains(call.sql, "tenant_ParentChildren") {
				deleteCalls = append(deleteCalls, call)
			}
			if call.kind == "insert" && strings.Contains(call.sql, "tenant_ParentChildren") {
				insertCalls = append(insertCalls, call)
			}
		}
		if len(deleteCalls) != 1 {
			t.Fatalf("expected one batch delete for cleared slice, got %#v (all calls: %#v)", deleteCalls, executor.execCalls)
		}
		gotDeletedRights := []int64{deleteCalls[0].args[1].(int64), deleteCalls[0].args[2].(int64)}
		slices.Sort(gotDeletedRights)
		if deleteCalls[0].args[0] != int64(1) || !reflect.DeepEqual(gotDeletedRights, []int64{2, 3}) {
			t.Fatalf("expected deleted right IDs [2, 3] for left=1, got %#v", deleteCalls[0].args)
		}
		if len(insertCalls) != 0 {
			t.Fatalf("expected no relation inserts on empty clear, got %#v", insertCalls)
		}
	})

	t.Run("skips relation diff when slice field is omitted", func(t *testing.T) {
		parentObj := buildParentModel(false)
		if models.IsAssignedField(parentObj.GetField("children")) {
			t.Fatal("expected children field to be unassigned when omitted")
		}
		executor := &fakeExecutor{
			responses: []fakeQueryResponse{
				parentStoredResponse,
			},
		}

		runner := newUpdateRunner(context.Background(), parentObj, executor, remoteProvider, modelCodec)
		if _, err := runner.Update(); err != nil {
			t.Fatalf("updateRunner.Update(omitted slice) failed: %v", err)
		}
		for _, call := range executor.execCalls {
			if call.kind == "exec" || call.kind == "insert" || strings.Contains(call.sql, "tenant_ParentChildren") {
				t.Fatalf("expected zero relation writes or relation queries when slice field is omitted, got %#v", executor.execCalls)
			}
		}
	})
}
