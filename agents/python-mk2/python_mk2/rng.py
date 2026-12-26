"""The piece sequence, derived by every peer from the meta's seed.

It reproduces the game's generator (Go's math/rand/v2) bit for bit: a 128-bit
PCG-XSL-RR, Lemire's bounded draw, a Fisher-Yates shuffle. Bag k comes from
PCG(seed, k), so any index is reachable directly.
"""

M64 = (1 << 64) - 1
_M128 = (1 << 128) - 1
_MUL = (2549297995355413924 << 64) | 4865540595714422341
_INC = (6364136223846793005 << 64) | 1442695040888963407
_CHEAP = 0xDA942042E4DD58B5

FULL_BAG = (0, 1, 2, 3, 4, 5, 6)


class PCG:
    """PCG-XSL-RR 128/64: hi is the seed, lo the stream."""

    __slots__ = ("state",)

    def __init__(self, hi, lo):
        self.state = ((hi & M64) << 64) | (lo & M64)

    def next(self):
        s = (self.state * _MUL + _INC) & _M128
        self.state = s
        hi, lo = s >> 64, s & M64
        hi ^= hi >> 32
        hi = (hi * _CHEAP) & M64
        hi ^= hi >> 48
        return (hi * (lo | 1)) & M64

    def uint64n(self, n):
        """A uniform value in [0, n), by Lemire's method."""
        if n & (n - 1) == 0:
            return self.next() & (n - 1)
        prod = self.next() * n
        hi, lo = prod >> 64, prod & M64
        if lo < n:
            thresh = ((1 << 64) - n) % n
            while lo < thresh:
                prod = self.next() * n
                hi, lo = prod >> 64, prod & M64
        return hi

    def shuffle(self, b):
        for i in range(len(b) - 1, 0, -1):
            j = self.uint64n(i + 1)
            b[i], b[j] = b[j], b[i]

    def perm(self, n):
        p = list(range(n))
        self.shuffle(p)
        return p


# Split pieces (meta split_pieces, gameplays §5): the seven types are dealt out
# among the teammates, and each seat's sequence is a bag of its own ration.

# The deal's PCG stream: bags count up from 0 and never reach it.
DEAL_STREAM = M64


def piece_sets(seed, seats):
    """Deal the seven types among the seats, one ascending list each: every type
    goes to somebody, every seat gets at least one, and past seven seats the
    types double up."""
    if seats <= 0:
        return []
    if seats == 1:
        return [list(FULL_BAG)]
    p = PCG(seed, DEAL_STREAM)
    order = p.perm(seats)
    sets = [[] for _ in range(seats)]
    deck = []
    for i in range(max(seats, 7)):
        if i % 7 == 0:
            deck = list(FULL_BAG)
            p.shuffle(deck)
        seat, pt = order[i % seats], deck[i % 7]
        if pt not in sets[seat]:
            sets[seat].append(pt)
    return [sorted(s) for s in sets]


def piece_set_for(seed, seats, slot):
    """The ration of seat `slot`; a slot outside the deal holds the whole bag."""
    sets = piece_sets(seed, seats)
    return sets[slot] if 0 <= slot < len(sets) else list(FULL_BAG)


def ration_seed(seed, ration):
    """The stream a ration draws its bags from: the seed mixed (splitmix64) with
    the ration's 7-bit mask, so different rations shuffle independently."""
    mask = 0
    for pt in ration:
        mask |= 1 << pt
    x = (seed + 0x9E3779B97F4A7C15 * (mask + 1)) & M64
    x ^= x >> 30
    x = (x * 0xBF58476D1CE4E5B9) & M64
    x ^= x >> 27
    x = (x * 0x94D049BB133111EB) & M64
    x ^= x >> 31
    return x


# The bag rule (meta bag, gameplays §1b): "double" shuffles two of every type
# together, "none" draws each piece independently off PCG(seed, index), anything
# else is the 7-bag. A ration follows the same rule.
BAG_SINGLE = ""
BAG_DOUBLE = "double"
BAG_NONE = "none"


def normalize_bag(kind):
    return kind if kind in (BAG_DOUBLE, BAG_NONE) else BAG_SINGLE


def bag_label(kind):
    return {BAG_DOUBLE: "double bag", BAG_NONE: "no bag"}.get(normalize_bag(kind), "7-bag")


def piece_at_bag(seed, ration, kind, index):
    """The piece at an index of the sequence over ration (empty: the seven types)
    under the given bag kind."""
    b = list(ration or FULL_BAG)
    stream = ration_seed(seed, ration) if ration else seed
    if kind == BAG_NONE:
        return b[PCG(stream, index).uint64n(len(b))]
    if kind == BAG_DOUBLE:
        b *= 2
    bag, pos = divmod(index, len(b))
    PCG(stream, bag).shuffle(b)
    return b[pos]
