package transfer

import (
	"encoding/hex"
	"strings"
)

type reportChild struct {
	Name  string
	Size  int64
	Known bool
}

type reportItem struct {
	From, To      string
	State         string
	Copied, Total int64
	Known         bool
}

type reportEntry struct {
	reportItem
	Merge    bool
	SortKey  string
	Children []reportChild
}

func (p plan) report(branch string) reportEntry {
	r := reportEntry{
		reportItem: reportItem{From: p.From, To: p.To}, Merge: p.MergeTarget != nil,
	}
	if r.Merge && branch != "." {
		for component := range strings.SplitSeq(branch, "/") {
			r.SortKey += "!" + strings.ToUpper(hex.EncodeToString([]byte(component)))
		}
	}
	switch p.Phase {
	case done:
		r.State = p.Outcome
	case merging:
		r.State = "merged"
	case waiting:
		r.State = "conflict"
	default:
		r.State = "running"
	}
	switch {
	case r.Merge:
		r.Known = true
		for _, child := range p.Children {
			r.Children = append(r.Children, reportChild{
				Name: child.Name, Size: child.Info.Size, Known: !child.Info.Mode.IsDir(),
			})
		}
	case p.Phase == done:
		r.Copied, r.Total, r.Known = p.Tree.Bytes, p.Tree.Bytes, true
	default:
		r.Total, r.Known = p.Origin.Size, !p.Origin.Mode.IsDir()
		if !r.Known {
			r.Total = 0
		}
	}
	return r
}
