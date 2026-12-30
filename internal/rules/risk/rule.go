package risk

import (
	"fmt"
	"unicode/utf8"

	"github.com/cottondesu/stateripple/internal/graph"
	"github.com/cottondesu/stateripple/internal/report"
	"github.com/cottondesu/stateripple/internal/snapshot"
)

const (
	MaxReportCauses      = 250000
	MaxReportStringBytes = snapshot.MaxInputBytes
)

type reportBudget struct {
	causeLimit  int
	stringLimit int
	causes      int
	strings     int
}

func defaultReportBudget() *reportBudget {
	return &reportBudget{
		causeLimit:  MaxReportCauses,
		stringLimit: MaxReportStringBytes,
	}
}

func (b *reportBudget) addString(s string) error {
	n := escaped(s)
	if n > b.stringLimit-b.strings {
		return fmt.Errorf("report string budget %d bytes exceeded", b.stringLimit)
	}
	b.strings += n
	return nil
}

func (b *reportBudget) addCause(c report.Cause) error {
	if b.causes >= b.causeLimit {
		return fmt.Errorf("report cause limit %d exceeded", b.causeLimit)
	}
	n := escaped(c.Source) + escaped(c.Reason)
	if c.Edge != nil {
		n += escaped(c.Edge.From) + escaped(c.Edge.To) + escaped(c.Edge.Kind)
	}
	if n > b.stringLimit-b.strings {
		return fmt.Errorf("report string budget %d bytes exceeded", b.stringLimit)
	}
	b.causes++
	b.strings += n
	return nil
}

func escapedJSON(s string) int {
	n, _ := escapedCounts(s)
	return n
}

func escaped(s string) int {
	jsonBytes, textExcess := escapedCounts(s)
	return jsonBytes + textExcess
}

func escapedCounts(s string) (jsonBytes, textExcess int) {
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			switch b {
			case '"', '\\', '\b', '\f', '\n', '\r', '\t':
				jsonBytes += 2
			case '<', '>', '&':
				jsonBytes += 6
			case 0x7f:
				jsonBytes++
				textExcess += 3
			default:
				if b < 0x20 {
					jsonBytes += 6
				} else {
					jsonBytes++
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\u2028' || r == '\u2029':
			jsonBytes += 6
		case size == 2:
			jsonBytes += 2
			textExcess += 4
		case size == 3:
			jsonBytes += 3
			textExcess += 3
		case size == 4:
			jsonBytes += 4
			textExcess += 6
		default:
			jsonBytes += 6
		}
		i += size
	}
	return jsonBytes, textExcess
}

type incoming struct {
	index int
	edge  graph.Edge
}

type rule struct {
	seeds   [][]snapshot.Seed
	initial []int
	edges   [][]incoming
}

func (r rule) Next(i int, previous []int) int {
	next := max(previous[i], r.initial[i])
	for _, in := range r.edges[i] {
		next = max(next, previous[in.index]-in.edge.Attenuation)
	}
	return next
}

func (r rule) seedCauses(i, value int, b *reportBudget) ([]report.Cause, error) {
	causes := []report.Cause{}
	if value == 0 {
		return causes, nil
	}
	for _, s := range r.seeds[i] {
		if s.Risk == value {
			c := report.Cause{Source: s.ID, Reason: s.Reason}
			if err := b.addCause(c); err != nil {
				return nil, err
			}
			causes = append(causes, c)
		}
	}
	return causes, nil
}

func (r rule) causes(i, value int, previous []int, b *reportBudget) ([]report.Cause, error) {
	causes, err := r.seedCauses(i, value, b)
	if err != nil || value == 0 {
		return causes, err
	}
	for _, in := range r.edges[i] {
		if previous[in.index]-in.edge.Attenuation == value {
			e := in.edge
			c := report.Cause{Source: e.From, Edge: &e, Reason: e.Kind}
			if err := b.addCause(c); err != nil {
				return nil, err
			}
			causes = append(causes, c)
		}
	}
	return causes, nil
}
