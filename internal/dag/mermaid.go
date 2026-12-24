// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package dag

import (
	"bytes"
	"fmt"
	"maps"
	"sort"
	"strings"
)

func MermaidEscapeLabel(s string) string {
	// Escape brackets and newlines for Mermaid labels
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	return fmt.Sprintf("\"%s\"", s)
}

// Mermaid produces a Mermaid flowchart representation of the graph.
// This is a minimal renderer that mirrors the DOT output semantics for
// nodes and edges
func (g *marshalGraph) Mermaid(opts *DotOpts) []byte {
	if opts == nil {
		opts = &DotOpts{
			DrawCycles: true,
			MaxDepth:   -1,
			Verbose:    true,
		}
	}

	var b bytes.Buffer

	// use left-to-right layout by default
	b.WriteString("flowchart LR\n")

	// Write nodes grouped into subgraphs (if present) to mirror DOT's clustering
	// behaviour.
	// Start with the top-level graph
	g.writeNodes(&b, opts)

	// Cycles are strongly connected components: the order of vertices
	// within a cycle does not follow the direction of the graph edges, so
	// consecutive pairs cannot be used to identify cycle edges. Instead,
	// an edge is part of a cycle when both of its endpoints belong to the
	// same cycle.
	var cycles []map[string]bool
	if opts.DrawCycles {
		for _, c := range g.Cycles {
			if len(c) < 2 {
				continue
			}
			cycle := make(map[string]bool, len(c))
			for _, v := range c {
				cycle[v.ID] = true
			}
			cycles = append(cycles, cycle)
		}
	}
	inCycle := func(src, tgt string) bool {
		for _, cycle := range cycles {
			if cycle[src] && cycle[tgt] {
				return true
			}
		}
		return false
	}

	// emit edges in deterministic order
	edgeKeys := make([]string, 0, len(g.Edges))
	edgeMap := make(map[string]*marshalEdge)
	for _, e := range g.Edges {
		key := e.Source + "->" + e.Target
		edgeKeys = append(edgeKeys, key)
		edgeMap[key] = e
	}
	sort.Strings(edgeKeys)

	drewCycle := false
	for _, key := range edgeKeys {
		e := edgeMap[key]
		src := g.vertexByID(e.Source)
		tgt := g.vertexByID(e.Target)
		if src == nil || tgt == nil {
			continue
		}

		b.WriteString(src.ID)
		b.WriteString(" --> ")
		b.WriteString(tgt.ID)
		if inCycle(e.Source, e.Target) {
			// mark with a CSS class we define below
			b.WriteString(":::cycle")
			drewCycle = true
		}
		b.WriteString("\n")
	}

	// define cycle class if needed
	if drewCycle {
		b.WriteString("classDef cycle stroke:#ff0000,stroke-width:2px;\n")
	}

	return b.Bytes()
}

func (mg *marshalGraph) writeNodes(b *bytes.Buffer, opts *DotOpts) {
	// if this is a named subgraph, emit a Mermaid subgraph block.
	if strings.TrimSpace(mg.Name) != "" {
		b.WriteString("subgraph ")
		b.WriteString(mg.Name)
		b.WriteString("\n")
	}

	// collect and sort vertices for deterministic output
	ids := make([]string, 0, len(mg.Vertices))
	for _, v := range mg.Vertices {
		ids = append(ids, v.ID)
	}
	sort.Strings(ids)

	for _, id := range ids {
		v := mg.vertexByID(id)
		if v == nil {
			continue
		}

		label := v.Name

		// obtain DOT-style node info if available and merge attributes
		attrs := map[string]string{}
		maps.Copy(attrs, v.Attrs)

		// label preference: attrs.label then name
		if l, ok := attrs["label"]; ok && strings.TrimSpace(l) != "" {
			label = l
		}

		// choose Mermaid node shape syntax based on DOT 'shape' attribute
		shape := strings.ToLower(attrs["shape"]) // may be empty

		var nodeDef string
		switch shape {
		case "diamond":
			nodeDef = fmt.Sprintf("%s{%s}", v.ID, MermaidEscapeLabel(label))
		case "box", "rectangle", "rect":
			nodeDef = fmt.Sprintf("%s[%s]", v.ID, MermaidEscapeLabel(label))
		case "ellipse", "oval":
			nodeDef = fmt.Sprintf("%s(%s)", v.ID, MermaidEscapeLabel(label))
		case "circle":
			nodeDef = fmt.Sprintf("%s((%s))", v.ID, MermaidEscapeLabel(label))
		default:
			// default to rectangle
			nodeDef = fmt.Sprintf("%s[%s]", v.ID, MermaidEscapeLabel(label))
		}

		b.WriteString(nodeDef)
		b.WriteString("\n")
	}

	// recurse into subgraphs
	for _, sg := range mg.Subgraphs {
		sg.writeNodes(b, opts)
	}

	if strings.TrimSpace(mg.Name) != "" {
		b.WriteString("end\n")
	}
}
