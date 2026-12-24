package orm

import (
	"context"
	"strings"
	"testing"

	cd "github.com/muidea/magicCommon/def"
	"github.com/muidea/magicOrm/internal/database/codec"
	"github.com/muidea/magicOrm/models"
	"github.com/muidea/magicOrm/provider"
	"github.com/muidea/magicOrm/provider/helper"
	"github.com/muidea/magicOrm/provider/remote"
)

type reconcileOldModel struct {
	ID        int64   `orm:"id key snowflake"`
	Namespace *string `orm:"namespace"`
}

type reconcileCurrentModel struct {
	ID        int64   `orm:"id key snowflake"`
	Namespace *string `orm:"namespace"`
	Audience  *string `orm:"audience"`
}

type reconcileDestructiveModel struct {
	ID int64 `orm:"id key snowflake"`
}

func reconcileModels(t *testing.T, current any) (provider.Provider, models.Model, models.Model) {
	t.Helper()
	previousObject, err := helper.GetObject(&reconcileOldModel{})
	if err != nil {
		t.Fatal(err)
	}
	currentObject, err := helper.GetObject(current)
	if err != nil {
		t.Fatal(err)
	}
	// The two Go test types intentionally model different revisions of one
	// persisted dynamic entity.
	currentObject.Name = previousObject.Name
	currentObject.PkgPath = previousObject.PkgPath

	remoteProvider := provider.NewRemoteProvider("reconcile-test", nil)
	previous, err := remoteProvider.RegisterModel(previousObject)
	if err != nil {
		t.Fatal(err)
	}
	currentModel, err := remoteProvider.RegisterModel(currentObject)
	if err != nil {
		t.Fatal(err)
	}
	return remoteProvider, previous, currentModel
}

func TestReconcileRunnerAddsNullableColumn(t *testing.T) {
	remoteProvider, previous, current := reconcileModels(t, &reconcileCurrentModel{})
	executor := &fakeExecutor{}
	runner := newReconcileRunner(context.Background(), previous, current, executor, remoteProvider, codec.New(remoteProvider, "cas"))
	if err := runner.Reconcile(); err != nil {
		t.Fatal(err)
	}
	if len(executor.execCalls) != 1 || !strings.Contains(executor.execCalls[0].sql, "ADD COLUMN") || !strings.Contains(executor.execCalls[0].sql, "audience") {
		t.Fatalf("expected one additive column statement, got %#v", executor.execCalls)
	}
}

func TestReconcileRunnerRejectsDestructiveChangesBeforeDDL(t *testing.T) {
	remoteProvider, previous, current := reconcileModels(t, &reconcileDestructiveModel{})
	executor := &fakeExecutor{}
	runner := newReconcileRunner(context.Background(), previous, current, executor, remoteProvider, codec.New(remoteProvider, "cas"))
	if err := runner.Reconcile(); err == nil || !strings.Contains(err.Error(), "schema migration required") {
		t.Fatalf("expected destructive migration error, got %v", err)
	}
	if len(executor.execCalls) != 0 {
		t.Fatalf("destructive update must not issue DDL: %#v", executor.execCalls)
	}
}

func TestReconcileDefaultChangesComparePhysicalColumns(t *testing.T) {
	for _, tt := range []struct {
		name, typeName string
		before, after  any
		migration      bool
	}{
		{name: "string runtime reference removed", typeName: "string", before: "$referenceExtData.entity.id"},
		{name: "integer runtime reference removed", typeName: "int64", before: "$referenceExtData.timeStamp"},
		{name: "stored numeric default changed", typeName: "int64", before: int64(1), after: int64(2), migration: true},
		{name: "stored numeric default removed", typeName: "int64", before: int64(1), migration: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := &remote.Object{Name: "record", PkgPath: "test", Fields: []*remote.Field{
				{Name: "id", Type: &remote.TypeImpl{Name: "int64"}, Spec: &remote.SpecImpl{PrimaryKey: true, ValueDeclare: "snowflake"}},
				{Name: "value", Type: &remote.TypeImpl{Name: tt.typeName}, Spec: &remote.SpecImpl{DefaultValue: tt.before}},
			}}
			next := old.Copy("test").(*remote.Object)
			next.Fields[1].Spec.DefaultValue = tt.after
			p := provider.NewRemoteProvider("default-test", nil)
			before, err := p.RegisterModel(old)
			if err != nil {
				t.Fatal(err)
			}
			after, err := p.RegisterModel(next)
			if err != nil {
				t.Fatal(err)
			}
			executor := &fakeExecutor{}
			runner := newReconcileRunner(context.Background(), before, after, executor, p, codec.New(p, "test"))
			err = runner.Reconcile()
			if tt.migration {
				if err == nil || !strings.Contains(err.Error(), "schema migration required") {
					t.Fatalf("expected migration rejection, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(executor.execCalls) != 0 {
				t.Fatalf("default comparison executed DDL: %#v", executor.execCalls)
			}
		})
	}
}

func TestReconcileAdditiveRunner(t *testing.T) {
	baseObject := func() *remote.Object {
		return &remote.Object{Name: "order", PkgPath: "/app", Fields: []*remote.Field{
			{Name: "id", Type: &remote.TypeImpl{Name: "int64"}, Spec: &remote.SpecImpl{PrimaryKey: true, ValueDeclare: "snowflake"}},
			{Name: "code", Type: &remote.TypeImpl{Name: "string"}, Spec: &remote.SpecImpl{Constraint: "req"}},
		}}
	}
	runCase := func(t *testing.T, mutate func(*remote.Object)) (*fakeExecutor, error) {
		t.Helper()
		old := baseObject()
		next := old.Copy("/app").(*remote.Object)
		mutate(next)
		p := provider.NewRemoteProvider("additive-test", nil)
		before, err := p.RegisterModel(old)
		if err != nil {
			t.Fatal(err)
		}
		after, err := p.RegisterModel(next)
		if err != nil {
			t.Fatal(err)
		}
		executor := &fakeExecutor{}
		runner := newAdditiveReconcileRunner(context.Background(), before, after, executor, p, codec.New(p, "app"))
		return executor, cd.ToStdError(runner.Reconcile())
	}

	t.Run("allows nullable column and non-unique index", func(t *testing.T) {
		executor, err := runCase(t, func(next *remote.Object) {
			next.Fields = append(next.Fields, &remote.Field{
				Name: "note",
				Type: &remote.TypeImpl{Name: "string", IsPtr: true},
				Spec: &remote.SpecImpl{},
			})
			next.Indexes = []models.Index{{Name: "idx_note", Fields: []string{"note"}}}
		})
		if err != nil {
			t.Fatalf("expected additive reconcile success, got %v", err)
		}
		if len(executor.execCalls) != 2 {
			t.Fatalf("expected ADD COLUMN + CREATE INDEX, got %#v", executor.execCalls)
		}
		if !strings.Contains(executor.execCalls[0].sql, "ADD COLUMN") || !strings.Contains(executor.execCalls[1].sql, "CREATE INDEX") {
			t.Fatalf("unexpected DDL statements: %#v", executor.execCalls)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(*remote.Object)
	}{
		{
			name: "rejects non-pointer column",
			mutate: func(next *remote.Object) {
				next.Fields = append(next.Fields, &remote.Field{
					Name: "count",
					Type: &remote.TypeImpl{Name: "int64"},
					Spec: &remote.SpecImpl{},
				})
			},
		},
		{
			name: "rejects nullable required column",
			mutate: func(next *remote.Object) {
				next.Fields = append(next.Fields, &remote.Field{
					Name: "reason",
					Type: &remote.TypeImpl{Name: "string", IsPtr: true},
					Spec: &remote.SpecImpl{Constraint: "req"},
				})
			},
		},
		{
			name: "rejects new unique constraint on added nullable column",
			mutate: func(next *remote.Object) {
				next.Fields = append(next.Fields, &remote.Field{
					Name: "extCode",
					Type: &remote.TypeImpl{Name: "string", IsPtr: true},
					Spec: &remote.SpecImpl{},
				})
				next.UniqueConstraints = []models.UniqueConstraint{{Name: "uq_ext_code", Fields: []string{"extCode"}}}
			},
		},
		{
			name: "rejects new unique constraint on existing table",
			mutate: func(next *remote.Object) {
				next.Fields[1].Spec.Constraint = "req"
				next.UniqueConstraints = []models.UniqueConstraint{{Name: "uq_code", Fields: []string{"code"}}}
			},
		},
		{
			name: "rejects dropped column",
			mutate: func(next *remote.Object) {
				next.Fields = next.Fields[:1]
			},
		},
		{
			name: "rejects type change",
			mutate: func(next *remote.Object) {
				next.Fields[1].Type = &remote.TypeImpl{Name: "int64"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor, err := runCase(t, tc.mutate)
			if err == nil || !strings.Contains(err.Error(), "schema migration required") {
				t.Fatalf("expected migration rejection, got %v", err)
			}
			if len(executor.execCalls) != 0 {
				t.Fatalf("rejected additive reconcile must not run DDL: %#v", executor.execCalls)
			}
		})
	}
}

func TestPreflightAdditiveReconcile(t *testing.T) {
	baseObject := func() *remote.Object {
		return &remote.Object{Name: "order", PkgPath: "/app", Fields: []*remote.Field{
			{Name: "id", Type: &remote.TypeImpl{Name: "int64"}, Spec: &remote.SpecImpl{PrimaryKey: true, ValueDeclare: "snowflake"}},
			{Name: "code", Type: &remote.TypeImpl{Name: "string"}, Spec: &remote.SpecImpl{Constraint: "req"}},
		}}
	}
	buildModels := func(t *testing.T, mutate func(*remote.Object)) (provider.Provider, models.Model, models.Model) {
		t.Helper()
		old := baseObject()
		next := old.Copy("/app").(*remote.Object)
		mutate(next)
		p := provider.NewRemoteProvider("preflight-additive-test", nil)
		before, err := p.RegisterModel(old)
		if err != nil {
			t.Fatal(err)
		}
		after, err := p.RegisterModel(next)
		if err != nil {
			t.Fatal(err)
		}
		return p, before, after
	}

	p, before, after := buildModels(t, func(next *remote.Object) {
		next.Fields = append(next.Fields, &remote.Field{
			Name: "note",
			Type: &remote.TypeImpl{Name: "string", IsPtr: true},
			Spec: &remote.SpecImpl{},
		})
		next.Indexes = []models.Index{{Name: "idx_note", Fields: []string{"note"}}}
	})
	if err := PreflightAdditiveReconcile(context.Background(), nil, after, p, "app"); err == nil || err.Code != cd.IllegalParam {
		t.Fatalf("expected IllegalParam for nil previous, got %v", err)
	}
	if err := PreflightAdditiveReconcile(context.Background(), before, nil, p, "app"); err == nil || err.Code != cd.IllegalParam {
		t.Fatalf("expected IllegalParam for nil desired, got %v", err)
	}
	if err := PreflightAdditiveReconcile(context.Background(), before, after, p, "app"); err != nil {
		t.Fatalf("expected pure-additive preflight success, got %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*remote.Object)
	}{
		{
			name: "rejects non-pointer column",
			mutate: func(next *remote.Object) {
				next.Fields = append(next.Fields, &remote.Field{
					Name: "count",
					Type: &remote.TypeImpl{Name: "int64"},
					Spec: &remote.SpecImpl{},
				})
			},
		},
		{
			name: "rejects nullable required column",
			mutate: func(next *remote.Object) {
				next.Fields = append(next.Fields, &remote.Field{
					Name: "reason",
					Type: &remote.TypeImpl{Name: "string", IsPtr: true},
					Spec: &remote.SpecImpl{Constraint: "req"},
				})
			},
		},
		{
			name: "rejects new unique constraint",
			mutate: func(next *remote.Object) {
				next.Fields = append(next.Fields, &remote.Field{
					Name: "extCode",
					Type: &remote.TypeImpl{Name: "string", IsPtr: true},
					Spec: &remote.SpecImpl{},
				})
				next.UniqueConstraints = []models.UniqueConstraint{{Name: "uq_ext_code", Fields: []string{"extCode"}}}
			},
		},
		{
			name: "rejects dropped column",
			mutate: func(next *remote.Object) {
				next.Fields = next.Fields[:1]
			},
		},
		{
			name: "rejects type change",
			mutate: func(next *remote.Object) {
				next.Fields[1].Type = &remote.TypeImpl{Name: "int64"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, before, after := buildModels(t, tc.mutate)
			err := PreflightAdditiveReconcile(context.Background(), before, after, p, "app")
			if err == nil || err.Code != cd.InvalidOperation || !strings.Contains(err.Error(), "schema migration required") {
				t.Fatalf("expected InvalidOperation migration rejection, got %v", err)
			}
		})
	}
}
