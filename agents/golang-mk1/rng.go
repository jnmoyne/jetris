package main

import (
	"math/rand/v2"
	"slices"
)

// The piece RNG. Every peer derives the same sequence from the game's seed: bag
// k is a shuffle drawn from PCG(seed, k), so any index is reachable directly.

var allPieces = []int{0, 1, 2, 3, 4, 5, 6}

// ---- the piece split (meta split_pieces, gameplays §5): the seven types dealt
// out between the seats of a playfield, each drawing from bags of its ration
// alone ----

// dealStream is the PCG stream the deal is drawn from: a number no bag reaches.
const dealStream = ^uint64(0)

// pieceSets deals the seven types among the seats: every type to somebody, at
// least one to every seat. Returns one ascending set per seat.
func pieceSets(seed uint64, seats int) [][]int {
	if seats <= 0 {
		return nil
	}
	rnd := rand.New(rand.NewPCG(seed, dealStream))
	shuffled := func(n int) []int {
		s := make([]int, n)
		for i := range s {
			s[i] = i
		}
		rnd.Shuffle(n, func(i, j int) { s[i], s[j] = s[j], s[i] })
		return s
	}
	order := shuffled(seats)
	sets := make([][]int, seats)
	var deck []int
	for i := range max(seats, 7) {
		if i%7 == 0 {
			deck = shuffled(7)
		}
		seat, pt := order[i%seats], deck[i%7]
		if !slices.Contains(sets[seat], pt) {
			sets[seat] = append(sets[seat], pt)
		}
	}
	for _, set := range sets {
		slices.Sort(set)
	}
	return sets
}

// pieceSetFor is the ration of a team's slot; a slot outside the deal holds the
// whole bag.
func pieceSetFor(seed uint64, seats, slot int) []int {
	sets := pieceSets(seed, seats)
	if slot < 0 || slot >= len(sets) {
		return allPieces
	}
	return sets[slot]
}

// rationSeed is the seed a ration draws its bags from: the game's, mixed
// (splitmix64) with the ration's bit mask.
func rationSeed(seed uint64, set []int) uint64 {
	var mask uint64
	for _, pt := range set {
		mask |= 1 << uint(pt)
	}
	x := seed + 0x9E3779B97F4A7C15*(mask+1)
	x ^= x >> 30
	x *= 0xBF58476D1CE4E5B9
	x ^= x >> 27
	x *= 0x94D049BB133111EB
	x ^= x >> 31
	return x
}

// ---- the bag rule (meta bag, gameplays §1b) ----

const (
	bagSingle = "" // the standard 7-bag; the field absent
	bagDouble = "double"
	bagNone   = "none"
)

// normalizeBag reads a kind this build does not know as the 7-bag, as the game
// does.
func normalizeBag(kind string) string {
	switch kind {
	case bagDouble, bagNone:
		return kind
	default:
		return bagSingle
	}
}

func bagLabel(kind string) string {
	switch kind {
	case bagDouble:
		return "double bag"
	case bagNone:
		return "no bag"
	default:
		return "7-bag"
	}
}

// pieceAtBag is the piece at index of the sequence over ration (all seven types
// when empty). "double" shuffles two of each type per bag, "none" draws every
// piece on its own.
func pieceAtBag(seed uint64, ration []int, kind string, index int) int {
	bag := allPieces
	if len(ration) > 0 {
		seed, bag = rationSeed(seed, ration), ration
	}
	switch kind {
	case bagNone:
		return bag[rand.New(rand.NewPCG(seed, uint64(index))).IntN(len(bag))]
	case bagDouble:
		bag = slices.Concat(bag, bag)
	default:
		bag = slices.Clone(bag)
	}
	n := len(bag)
	rand.New(rand.NewPCG(seed, uint64(index/n))).Shuffle(n, func(i, j int) { bag[i], bag[j] = bag[j], bag[i] })
	return bag[index%n]
}
