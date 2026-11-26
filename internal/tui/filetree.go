package tui

import (
	"path"
	"sort"
	"strings"

	"github.com/melqtx/tork/internal/engine"
)

type fileNode struct {
	name          string
	children      []*fileNode
	fileIdx       int
	length        int64
	depth         int
	collapsed     bool
	leaves        []int     // cached descendant file indices for checkbox/toggle rendering
	parent        *fileNode // parent folder pointer for O(depth) selection count propagation
	includedCount int       // cached count of included descendant files
	countsValid   bool      // true once includedCount is synced with previewModel.excluded
	risk          string    // cached riskFor(f.Path) for file nodes
	icon          string    // cached fileKind icon for file nodes
}

func buildFileTree(files []engine.FileInfo) *fileNode {
	root := &fileNode{fileIdx: -1}
	dirMaps := map[*fileNode]map[string]*fileNode{}
	fileMaps := map[*fileNode]map[string]*fileNode{}

	for _, f := range files {
		parts := splitTorrentPath(f.Path)
		if len(parts) == 0 {
			parts = []string{"?"}
		}
		cur := root
		cur.length += f.Length
		for i, part := range parts {
			last := i == len(parts)-1
			if last {
				if fileMaps[cur] == nil {
					fileMaps[cur] = map[string]*fileNode{}
				}
				n := fileMaps[cur][part]
				if n == nil {
					icon, _ := fileKind(part)
					n = &fileNode{name: part, fileIdx: f.Index, parent: cur, risk: riskFor(f.Path), icon: icon}
					fileMaps[cur][part] = n
					cur.children = append(cur.children, n)
				}
				n.length = f.Length
				n.fileIdx = f.Index
				n.risk = riskFor(f.Path)
				continue
			}
			if dirMaps[cur] == nil {
				dirMaps[cur] = map[string]*fileNode{}
			}
			next := dirMaps[cur][part]
			if next == nil {
				next = &fileNode{name: part, fileIdx: -1, parent: cur}
				dirMaps[cur][part] = next
				cur.children = append(cur.children, next)
			}
			next.length += f.Length
			cur = next
		}
	}
	sortFileTree(root, -1)
	cacheLeaves(root)
	return root
}

func cacheLeaves(n *fileNode) []int {
	if n.fileIdx >= 0 {
		n.leaves = []int{n.fileIdx}
		return n.leaves
	}
	n.leaves = n.leaves[:0]
	for _, child := range n.children {
		n.leaves = append(n.leaves, cacheLeaves(child)...)
	}
	return n.leaves
}

func splitTorrentPath(p string) []string {
	p = path.Clean(strings.ReplaceAll(p, "\\", "/"))
	if p == "." || p == "/" {
		return nil
	}
	parts := strings.Split(strings.Trim(p, "/"), "/")
	out := parts[:0]
	for _, part := range parts {
		if part != "" && part != "." {
			out = append(out, part)
		}
	}
	return out
}

func sortFileTree(n *fileNode, depth int) {
	n.depth = max(0, depth)
	sort.SliceStable(n.children, func(i, j int) bool {
		a, b := n.children[i], n.children[j]
		if (a.fileIdx < 0) != (b.fileIdx < 0) {
			return a.fileIdx < 0
		}
		return strings.ToLower(a.name) < strings.ToLower(b.name)
	})
	for _, c := range n.children {
		c.parent = n
		sortFileTree(c, depth+1)
	}
}

func (n *fileNode) flatten(out *[]*fileNode) {
	for _, c := range n.children {
		*out = append(*out, c)
		if c.fileIdx < 0 && !c.collapsed {
			c.flatten(out)
		}
	}
}

func (n *fileNode) leafIndices(out *[]int) {
	if len(n.leaves) > 0 {
		*out = append(*out, n.leaves...)
		return
	}
	// Keep hand-built nodes useful in tests and callers that have not gone
	// through buildFileTree. Production trees take the cached path above.
	if n.fileIdx >= 0 {
		*out = append(*out, n.fileIdx)
		return
	}
	for _, child := range n.children {
		child.leafIndices(out)
	}
}

type checkState int

const (
	checkAll checkState = iota
	checkNone
	checkMixed
)

func (n *fileNode) cachedCheckState() checkState {
	total := len(n.leaves)
	if total == 0 {
		if n.fileIdx >= 0 {
			total = 1
		} else {
			return checkNone
		}
	}
	switch n.includedCount {
	case 0:
		return checkNone
	case total:
		return checkAll
	default:
		return checkMixed
	}
}

func syncTreeCounts(n *fileNode, excluded map[int]bool) int {
	if n == nil {
		return 0
	}
	if n.fileIdx >= 0 {
		if !excluded[n.fileIdx] {
			n.includedCount = 1
		} else {
			n.includedCount = 0
		}
		n.countsValid = true
		return n.includedCount
	}
	sum := 0
	for _, c := range n.children {
		c.parent = n
		sum += syncTreeCounts(c, excluded)
	}
	n.includedCount = sum
	n.countsValid = true
	return sum
}

func (n *fileNode) adjustIncludedUp(delta int) {
	if delta == 0 {
		return
	}
	for cur := n; cur != nil; cur = cur.parent {
		if cur.countsValid {
			cur.includedCount += delta
		}
	}
}

func (n *fileNode) setSubtreeIncluded(include bool) {
	if n == nil {
		return
	}
	if n.fileIdx >= 0 {
		if include {
			n.includedCount = 1
		} else {
			n.includedCount = 0
		}
		n.countsValid = true
		return
	}
	if include {
		n.includedCount = len(n.leaves)
	} else {
		n.includedCount = 0
	}
	n.countsValid = true
	for _, c := range n.children {
		c.setSubtreeIncluded(include)
	}
}

func nodeCheck(n *fileNode, excluded map[int]bool) checkState {
	leaves := n.leaves
	if len(leaves) == 0 {
		n.leafIndices(&leaves)
	}
	if len(leaves) == 0 {
		return checkNone
	}
	included := 0
	for _, idx := range leaves {
		if !excluded[idx] {
			included++
		}
	}
	switch included {
	case 0:
		return checkNone
	case len(leaves):
		return checkAll
	default:
		return checkMixed
	}
}

func countDirs(n *fileNode) int {
	if n == nil {
		return 0
	}
	total := 0
	for _, c := range n.children {
		if c.fileIdx < 0 {
			total++
			total += countDirs(c)
		}
	}
	return total
}
