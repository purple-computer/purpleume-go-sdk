package rtc

import "sort"

// Room placement inside a location.
//
// A location (pop) may hold several edges with the same round-trip time.
// Left to RTT and load, the participants of one room would spread over them
// and the edges would have to relay the room to each other. Instead every
// client orders the edges of one location by the same rendezvous weight of
// the room name, so the participants of a room meet on one edge, and the
// rooms of a location spread over its edges. Every SDK computes the same
// weight: sdk/go/testdata/edge_placement_vectors.json holds the vectors (the other SDKs keep copies).

// placementWeight is the rendezvous weight of an edge for a room: FNV-1a
// (32 bits) over the UTF-8 bytes of room, a line feed and edgeID, then the
// MurmurHash3 finaliser.
func placementWeight(room, edgeID string) uint32 {
	h := uint32(0x811c9dc5)
	add := func(b byte) {
		h ^= uint32(b)
		h *= 0x01000193
	}
	for i := 0; i < len(room); i++ {
		add(room[i])
	}
	add('\n')
	for i := 0; i < len(edgeID); i++ {
		add(edgeID[i])
	}
	h ^= h >> 16
	h *= 0x85ebca6b
	h ^= h >> 13
	h *= 0xc2b2ae35
	h ^= h >> 16
	return h
}

// placedEdge is an edge that answered, as rankEdges needs it.
type placedEdge struct {
	id, pop string
	score   float64 // round-trip time plus load, lower is better
}

// rankEdges orders edges that answered: locations by their best score, and
// inside a location the edges by their weight for room (highest first, then
// by id), or by score when room is empty. An edge without a pop is a
// location of its own. It returns indexes into edges.
func rankEdges(edges []placedEdge, room string) []int {
	type group struct {
		best    float64
		members []int
	}
	var groups []*group
	byPop := map[string]*group{}
	for i, e := range edges {
		pop := e.pop
		if pop == "" {
			pop = "\x00" + e.id
		}
		g := byPop[pop]
		if g == nil {
			g = &group{best: e.score}
			byPop[pop] = g
			groups = append(groups, g)
		}
		g.best = min(g.best, e.score)
		g.members = append(g.members, i)
	}
	sort.SliceStable(groups, func(a, b int) bool { return groups[a].best < groups[b].best })
	out := make([]int, 0, len(edges))
	for _, g := range groups {
		m := g.members
		sort.SliceStable(m, func(a, b int) bool {
			x, y := edges[m[a]], edges[m[b]]
			if room == "" {
				return x.score < y.score
			}
			wx, wy := placementWeight(room, x.id), placementWeight(room, y.id)
			if wx != wy {
				return wx > wy
			}
			return x.id < y.id
		})
		out = append(out, m...)
	}
	return out
}
