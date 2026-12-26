package rng

import (
	"math/rand/v2"
	"slices"

	"jetris/internal/config"
	"jetris/internal/game"
)

// Sequence is a game's piece sequence, a pure function of its seed. Every
// number drawn in this package is protocol: every peer and the agents' ports
// must compute the same ones.
type Sequence struct {
	seed uint64
	set  []game.PieceType
	bag  config.Bag
}

// New is the sequence of an ordinary game: the 7-bag.
func New(seed uint64) *Sequence {
	return NewBag(seed, nil, config.BagSingle)
}

// NewBag is a sequence over set, or over the seven types if it is empty,
// dealt the way bag says. A set's draws are salted with it (rationSeed).
func NewBag(seed uint64, set []game.PieceType, bag config.Bag) *Sequence {
	if len(set) == 0 {
		return &Sequence{seed: seed, set: allPieces[:], bag: bag.Normalized()}
	}
	set = slices.Compact(slices.Sorted(slices.Values(set)))
	return &Sequence{seed: rationSeed(seed, set), set: set, bag: bag.Normalized()}
}

var allPieces = [7]game.PieceType{
	game.PieceI, game.PieceO, game.PieceT,
	game.PieceS, game.PieceZ, game.PieceJ, game.PieceL,
}

// Piece returns the index-th piece: a bag is a shuffle seeded by its number,
// and without a bag each piece is a draw seeded by its index.
func (s *Sequence) Piece(index uint64) game.PieceType {
	if s.bag == config.BagNone {
		r := rand.New(rand.NewPCG(s.seed, index))
		return s.set[r.IntN(len(s.set))]
	}
	pieces := slices.Clone(s.set)
	if s.bag == config.BagDouble {
		pieces = append(pieces, s.set...)
	}
	n := uint64(len(pieces))
	r := rand.New(rand.NewPCG(s.seed, index/n))
	r.Shuffle(len(pieces), func(i, j int) { pieces[i], pieces[j] = pieces[j], pieces[i] })
	return pieces[index%n]
}

// dealStream is the PCG stream of PieceSets, a number no bag reaches.
const dealStream = ^uint64(0)

// PieceSets deals the seven types out among the seats, one set each in piece
// order (GameMeta.SplitPieces). Every type goes to somebody and every seat
// gets one; past seven seats they double up.
func PieceSets(seed uint64, seats int) [][]game.PieceType {
	if seats <= 0 {
		return nil
	}
	r := rand.New(rand.NewPCG(seed, dealStream))

	// So that which seats get the bigger rations is random too.
	order := r.Perm(seats)

	// One card at a time off a deck of the seven, reshuffled when it runs
	// out.
	sets := make([][]game.PieceType, seats)
	deck := allPieces
	for i := range max(seats, len(allPieces)) {
		if i%len(allPieces) == 0 {
			deck = allPieces
			r.Shuffle(len(deck), func(a, b int) { deck[a], deck[b] = deck[b], deck[a] })
		}
		seat, pt := order[i%seats], deck[i%len(allPieces)]
		if !slices.Contains(sets[seat], pt) {
			sets[seat] = append(sets[seat], pt)
		}
	}
	for _, set := range sets {
		slices.Sort(set)
	}
	return sets
}

// rationSeed mixes (splitmix64) the game's seed with the ration, so that
// different rations shuffle independently.
func rationSeed(seed uint64, set []game.PieceType) uint64 {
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
