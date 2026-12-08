package local

import (
	"testing"

	"github.com/muidea/magicOrm/models"
)

type indexedSample struct {
	ID    int64  `orm:"id key auto" view:"detail,lite"`
	Owner string `orm:"owner" view:"detail,lite"`
	Name  string `orm:"name" view:"detail,lite"`
}

func (*indexedSample) GetIndexes() []models.Index {
	return []models.Index{{Name: "idx_sample_owner_name", Fields: []string{"owner", "name"}}}
}

type plainSample struct {
	ID int64 `orm:"id key auto" view:"detail,lite"`
}

func TestLocalObjectGetIndexesAndDefensiveCopy(t *testing.T) {
	indexedModel, err := GetEntityModel(&indexedSample{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := models.GetIndexes(indexedModel)
	if len(got) != 1 || got[0].Name != "idx_sample_owner_name" || len(got[0].Fields) != 2 || got[0].Fields[0] != "owner" || got[0].Fields[1] != "name" {
		t.Fatalf("unexpected local indexes: %+v", got)
	}
	got[0].Fields[0] = "mutated"
	again := models.GetIndexes(indexedModel)
	if again[0].Fields[0] != "owner" {
		t.Fatalf("index fields were not defensively copied: %+v", again)
	}
	if err := models.ValidateIndexes(indexedModel); err != nil {
		t.Fatalf("ValidateIndexes failed: %v", err)
	}

	plainModel, err := GetEntityModel(&plainSample{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plainGot := models.GetIndexes(plainModel); len(plainGot) != 0 {
		t.Fatalf("expected no indexes for plain model, got %+v", plainGot)
	}
}
