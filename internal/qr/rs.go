package qr

// GF(256) with the field polynomial x^8+x^4+x^3+x^2+1 (0x11D) and generator element 2.
var gfExp, gfLog = func() (exp [512]byte, log [256]byte) {
	x := 1
	for i := range 255 {
		exp[i] = byte(x)
		log[x] = byte(i)
		x <<= 1
		if x&0x100 != 0 {
			x ^= 0x11D
		}
	}
	for i := 255; i < 512; i++ {
		exp[i] = exp[i-255]
	}
	return
}()

func gfMul(a, b byte) byte {
	if a == 0 || b == 0 {
		return 0
	}
	return gfExp[int(gfLog[a])+int(gfLog[b])]
}

// generator is the Reed-Solomon generator polynomial (x-a^0)(x-a^1)...(x-a^(n-1)), highest
// degree first, its leading 1 included.
func generator(n int) []byte {
	g := []byte{1}
	for i := range n {
		next := make([]byte, len(g)+1)
		for j, c := range g {
			next[j] ^= c
			next[j+1] ^= gfMul(c, gfExp[i])
		}
		g = next
	}
	return g
}

// ecCodewords is the remainder of data(x)*x^n divided by gen, n = len(gen)-1.
func ecCodewords(data, gen []byte) []byte {
	n := len(gen) - 1
	r := make([]byte, len(data)+n)
	copy(r, data)
	for i := range data {
		f := r[i]
		if f == 0 {
			continue
		}
		for j := 1; j <= n; j++ {
			r[i+j] ^= gfMul(gen[j], f)
		}
	}
	return r[len(data):]
}
