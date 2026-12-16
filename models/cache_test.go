package models

import (
	"runtime"
	"testing"

	cd "github.com/muidea/magicCommon/def"
)

type cacheTestModel struct{}

func (m *cacheTestModel) GetName() string                     { return "sample" }
func (m *cacheTestModel) GetShowName() string                 { return "sample" }
func (m *cacheTestModel) GetPkgPath() string                  { return "sample" }
func (m *cacheTestModel) GetPkgKey() string                   { return "sample" }
func (m *cacheTestModel) GetDescription() string              { return "" }
func (m *cacheTestModel) GetFields() Fields                   { return nil }
func (m *cacheTestModel) SetFieldValue(string, any) *cd.Error { return nil }
func (m *cacheTestModel) SetPrimaryFieldValue(any) *cd.Error  { return nil }
func (m *cacheTestModel) GetPrimaryField() Field              { return nil }
func (m *cacheTestModel) GetField(string) Field               { return nil }
func (m *cacheTestModel) Interface(bool) any                  { return nil }
func (m *cacheTestModel) Copy(ViewDeclare) Model              { return m }
func (m *cacheTestModel) Reset()                              {}

func TestModelCacheNoGoroutineLeakAndCRUD(t *testing.T) {
	runtime.GC()
	baseline := runtime.NumGoroutine()

	for i := 0; i < 64; i++ {
		c := NewCache()
		m := &cacheTestModel{}
		c.Put("k", m)
		if got := c.Fetch("k"); got != m {
			t.Fatalf("Fetch() = %v, want %v", got, m)
		}
		c.Remove("k")
		if got := c.Fetch("k"); got != nil {
			t.Fatalf("Fetch() after Remove = %v, want nil", got)
		}
		c.Put("k", m)
		c.Reset()
		if got := c.Fetch("k"); got != nil {
			t.Fatalf("Fetch() after Reset = %v, want nil", got)
		}
	}

	runtime.GC()
	after := runtime.NumGoroutine()
	if after > baseline+2 {
		t.Fatalf("NewCache leaked goroutines: baseline=%d after=%d", baseline, after)
	}
}
