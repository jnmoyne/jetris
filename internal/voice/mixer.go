package voice

// Mix sums srcs into dst, clamped, in the caller's scratch: the audio thread
// must not allocate.
func Mix(dst []int16, scratch *[FrameSamples]int32, srcs ...[]int16) {
	n := min(len(dst), FrameSamples)
	clear(scratch[:n])
	for _, src := range srcs {
		for i, s := range src[:min(n, len(src))] {
			scratch[i] += int32(s)
		}
	}
	for i, s := range scratch[:n] {
		dst[i] = clampSample(s)
	}
}
