package registryoverrides

import (
	"sync"
	"testing"

	. "github.com/onsi/gomega"
)

func TestCopy(t *testing.T) {
	t.Run("When overrides is nil it should return nil", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(Copy(nil)).To(BeNil())
		g.Expect(CopyOpenShiftImageRegistryOverrides(nil)).To(BeNil())
	})

	t.Run("When overrides is empty it should return empty map", func(t *testing.T) {
		g := NewWithT(t)
		empty := map[string][]string{}
		result := Copy(empty)
		g.Expect(result).To(Equal(empty))
		g.Expect(result).ToNot(BeNil())
	})

	t.Run("When mirrors are nil it should preserve nil slices", func(t *testing.T) {
		g := NewWithT(t)
		input := map[string][]string{
			"quay.io":                   nil,
			"registry.example.com":      {},
			"quay.io/openshift-release": {"mirror.example.com/openshift-release"},
		}
		result := Copy(input)
		g.Expect(result).To(Equal(input))
		g.Expect(result["quay.io"]).To(BeNil())
		g.Expect(result["registry.example.com"]).ToNot(BeNil())
		g.Expect(result["registry.example.com"]).To(HaveLen(0))
	})

	t.Run("When input is modified it should preserve the copy", func(t *testing.T) {
		g := NewWithT(t)
		input := map[string][]string{
			"quay.io": {"mirror-a.example.com", "mirror-b.example.com"},
		}
		copied := Copy(input)
		input["quay.io"][0] = "mutated.example.com"
		input["new-source.example.com"] = []string{"new-mirror.example.com"}
		delete(input, "quay.io")

		g.Expect(copied).To(Equal(map[string][]string{
			"quay.io": {"mirror-a.example.com", "mirror-b.example.com"},
		}))

		copied["quay.io"][0] = "mutated-copy.example.com"
		g.Expect(copied["quay.io"][0]).To(Equal("mutated-copy.example.com"))
	})

	t.Run("When Copy alias is used it should return same result", func(t *testing.T) {
		g := NewWithT(t)
		input := map[string][]string{"quay.io": {"mirror.example.com"}}
		g.Expect(CopyOpenShiftImageRegistryOverrides(input)).To(Equal(Copy(input)))
	})
}

func TestStore_Get(t *testing.T) {
	t.Run("When Store is empty it should return nil", func(t *testing.T) {
		g := NewWithT(t)
		var s Store
		g.Expect(s.Get()).To(BeNil())
		g.Expect(s.Load()).To(BeNil())
	})

	t.Run("When overrides are set it should return defensive copies", func(t *testing.T) {
		g := NewWithT(t)
		var s Store
		input := map[string][]string{
			"quay.io": {"mirror-a.example.com", "mirror-b.example.com"},
		}
		s.Set(input)

		// Mutating input should not affect store
		input["quay.io"][0] = "mutated-input.example.com"
		input["new-source.example.com"] = []string{"new-mirror.example.com"}
		g.Expect(s.Get()).To(Equal(map[string][]string{
			"quay.io": {"mirror-a.example.com", "mirror-b.example.com"},
		}))

		// Mutating Get result should not affect store
		out := s.Get()
		out["quay.io"][0] = "mutated-output.example.com"
		delete(out, "quay.io")
		g.Expect(s.Get()).To(Equal(map[string][]string{
			"quay.io": {"mirror-a.example.com", "mirror-b.example.com"},
		}))

		// Load returns immutable snapshot without copy
		loaded := s.Load()
		g.Expect(loaded).To(Equal(map[string][]string{
			"quay.io": {"mirror-a.example.com", "mirror-b.example.com"},
		}))
	})
}

func TestStore_Set(t *testing.T) {
	t.Run("When overrides are cleared it should preserve nil and empty snapshots", func(t *testing.T) {
		g := NewWithT(t)
		var s Store
		s.Set(map[string][]string{"quay.io": {"mirror.example.com"}})
		g.Expect(s.Get()).To(Equal(map[string][]string{"quay.io": {"mirror.example.com"}}))

		s.Set(nil)
		g.Expect(s.Get()).To(BeNil())

		s.Set(map[string][]string{})
		g.Expect(s.Get()).To(Equal(map[string][]string{}))
		g.Expect(s.Get()).ToNot(BeNil())

		s.Set(map[string][]string{"quay.io": nil, "registry.example.com": {}})
		g.Expect(s.Get()).To(Equal(map[string][]string{"quay.io": nil, "registry.example.com": {}}))
		g.Expect(s.Get()["quay.io"]).To(BeNil())
	})

	t.Run("When published concurrently it should remain race-free", func(t *testing.T) {
		var s Store
		var wg sync.WaitGroup
		stop := make(chan struct{})

		// Concurrent readers
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = s.Get()
					_ = s.Load()
				}
			}
		}()

		// Concurrent writers
		for i := 0; i < 50; i++ {
			s.Set(map[string][]string{"quay.io": {"mirror.example.com"}})
			s.Set(nil)
		}

		close(stop)
		wg.Wait()
	})
}

func TestStore_Load(t *testing.T) {
	t.Run("When snapshot is loaded it should return same instance without copy", func(t *testing.T) {
		g := NewWithT(t)
		var s Store
		input := map[string][]string{"quay.io": {"mirror.example.com"}}
		s.Set(input)
		loaded := s.Load()
		g.Expect(loaded).To(Equal(input))
		g.Expect(s.Get()).To(Equal(loaded))
	})
}
