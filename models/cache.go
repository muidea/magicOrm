package models

import "sync"

// Cache Model Cache
type Cache interface {
	Reset()

	Put(name string, vModel Model)

	Fetch(name string) Model

	Remove(name string)
}

type impl struct {
	mu     sync.RWMutex
	models map[string]Model
}

// NewCache new modelInfo cache
func NewCache() Cache {
	return &impl{models: make(map[string]Model)}
}

func (s *impl) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.models)
}

func (s *impl) Put(name string, vModel Model) {
	if name == "" || vModel == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.models == nil {
		s.models = make(map[string]Model)
	}
	s.models[name] = vModel
}

func (s *impl) Fetch(name string) Model {
	if name == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.models[name]
}

func (s *impl) Remove(name string) {
	if name == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.models, name)
}
