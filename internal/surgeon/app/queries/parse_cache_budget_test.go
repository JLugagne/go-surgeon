package queries

import (
	"go/ast"
	"go/token"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func syntheticParsedFile(srcBytes, decls int) *parsedFile {
	f := &ast.File{Name: ast.NewIdent("p")}
	for range decls {
		f.Decls = append(f.Decls, &ast.GenDecl{Tok: token.VAR})
	}
	return &parsedFile{src: make([]byte, srcBytes), file: f}
}

func TestFileParseCache_ByteBudgetEvictsLRU(t *testing.T) {
	var c fileParseCache
	p1 := syntheticParsedFile(1000, 2)
	p2 := syntheticParsedFile(1000, 2)
	p3 := syntheticParsedFile(1000, 2)
	p4 := syntheticParsedFile(1000, 2)
	w := estimateParsedCacheWeight(p1)
	requirePositive := func(v int64) {
		if v <= 0 {
			t.Fatalf("expected positive weight, got %d", v)
		}
	}
	requirePositive(w)

	c.max = 100 // count cap must not be what triggers eviction here
	c.maxBytes = w*2 + 1
	now := time.Now()
	c.store("a", now, 1, p1)
	c.store("b", now, 1, p2)
	c.store("c", now, 1, p3)

	assert.Equal(t, 2, c.size(), "byte budget should retain only two entries")
	assert.LessOrEqual(t, c.bytesUsed(), c.maxBytes)
	_, ok := c.lookup("a", now, 1)
	assert.False(t, ok, "least-recently-used entry should be evicted")
	_, ok = c.lookup("b", now, 1) // promote b to MRU
	assert.True(t, ok)
	_, ok = c.lookup("c", now, 1)
	assert.True(t, ok)

	// c was looked up last, so b is now the LRU entry and must be evicted
	// when d is stored.
	c.store("d", now, 1, p4)
	_, ok = c.lookup("b", now, 1)
	assert.False(t, ok)
	_, ok = c.lookup("c", now, 1)
	assert.True(t, ok)
	assert.LessOrEqual(t, c.bytesUsed(), c.maxBytes)
}

func TestFileParseCache_SingleOversizedEntryNotRetained(t *testing.T) {
	var c fileParseCache
	p := syntheticParsedFile(10_000, 50)
	w := estimateParsedCacheWeight(p)
	c.maxBytes = w / 2
	c.store("big", time.Now(), 1, p)
	assert.Equal(t, 0, c.size())
	assert.Equal(t, int64(0), c.bytesUsed())
	_, ok := c.lookup("big", time.Now(), 1)
	assert.False(t, ok)
}

func TestFileParseCache_ByteAccountingOnReplaceAndStale(t *testing.T) {
	var c fileParseCache
	now := time.Now()
	small := syntheticParsedFile(100, 0)
	large := syntheticParsedFile(10_000, 20)

	c.store("a", now, 1, small)
	assert.Equal(t, estimateParsedCacheWeight(small), c.bytesUsed())

	// Replacing the same key with a larger parse must adjust bytes, not add.
	c.store("a", now, 2, large)
	assert.Equal(t, estimateParsedCacheWeight(large), c.bytesUsed())

	// A stale lookup (mtime/size changed) drops the entry and its weight.
	_, ok := c.lookup("a", now.Add(time.Second), 3)
	assert.False(t, ok)
	assert.Equal(t, int64(0), c.bytesUsed())
	assert.Equal(t, 0, c.size())
}

func TestEstimateParsedCacheWeight_ScalesWithSourceAndAST(t *testing.T) {
	small := estimateParsedCacheWeight(syntheticParsedFile(100, 1))
	largerSrc := estimateParsedCacheWeight(syntheticParsedFile(1000, 1))
	moreNodes := estimateParsedCacheWeight(syntheticParsedFile(100, 20))
	assert.Greater(t, largerSrc, small)
	assert.Greater(t, moreNodes, small)
}
