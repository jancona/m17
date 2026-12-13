package modem

import (
	"container/ring"
	"fmt"
	"math"

	"github.com/jancona/m17"
)

const (
	//CC1200 User's Guide, p. 24
	//0xAD is `DEVIATION_M`, 2097152=2^21
	//+1.0 is the symbol for +0.8kHz
	//40.0e3 is F_TCXO in kHz
	//129 is `CFM_RX_DATA_OUT` register value at max. F_DEV
	//datasheet might have this wrong (it says 64)

	RXSymbolScalingCoeff = (1.0 / (0.8 / (40.0e3 / 2097152 * 0xAD) * 130.0))

	//0xAD is `DEVIATION_M`, 2097152=2^21
	//+0.8kHz is the deviation for symbol +1
	//40.0e3 is F_TCXO in kHz
	//64 is `CFM_TX_DATA_IN` register value for max. F_DEV

	TXSymbolScalingCoeff = (0.8 / ((40.0e3 / 2097152) * 0xAD) * 64.0)
)

var transmitGain = float32(math.Sqrt(5))

// alpha=0.5, span=8, sps=10, gain=sqrt(sps)
// var rrcTaps10 = []float32{
// 	-0.003195702904062,
// 	-0.002930279157647,
// 	-0.001940667871554,
// 	-0.000356087678024,
// 	0.001547011339078,
// 	0.003389554791180,
// 	0.004761898604226,
// 	0.005310860846139,
// 	0.004824746306020,
// 	0.003297923526849,
// 	0.000958710871219,
// 	-0.001749908029792,
// 	-0.004238694106631,
// 	-0.005881783042102,
// 	-0.006150256456781,
// 	-0.004745376707652,
// 	-0.001704189656474,
// 	0.002547854551540,
// 	0.007215575568845,
// 	0.011231038205364,
// 	0.013421952197061,
// 	0.012730475385624,
// 	0.008449554307304,
// 	0.000436744366018,
// 	-0.010735380379192,
// 	-0.023726883538258,
// 	-0.036498030780605,
// 	-0.046500883189991,
// 	-0.050979050576000,
// 	-0.047340680079891,
// 	-0.033554880492652,
// 	-0.008513823955726,
// 	0.027696543159614,
// 	0.073664520037517,
// 	0.126689053778116,
// 	0.182990955139334,
// 	0.238080025892860,
// 	0.287235637987092,
// 	0.326040247765297,
// 	0.350895727088113,
// 	0.359452932027608,
// 	0.350895727088113,
// 	0.326040247765297,
// 	0.287235637987092,
// 	0.238080025892860,
// 	0.182990955139334,
// 	0.126689053778116,
// 	0.073664520037517,
// 	0.027696543159614,
// 	-0.008513823955726,
// 	-0.033554880492652,
// 	-0.047340680079891,
// 	-0.050979050576000,
// 	-0.046500883189991,
// 	-0.036498030780605,
// 	-0.023726883538258,
// 	-0.010735380379192,
// 	0.000436744366018,
// 	0.008449554307304,
// 	0.012730475385624,
// 	0.013421952197061,
// 	0.011231038205364,
// 	0.007215575568845,
// 	0.002547854551540,
// 	-0.001704189656474,
// 	-0.004745376707652,
// 	-0.006150256456781,
// 	-0.005881783042102,
// 	-0.004238694106631,
// 	-0.001749908029792,
// 	0.000958710871219,
// 	0.003297923526849,
// 	0.004824746306020,
// 	0.005310860846139,
// 	0.004761898604226,
// 	0.003389554791180,
// 	0.001547011339078,
// 	-0.000356087678024,
// 	-0.001940667871554,
// 	-0.002930279157647,
// 	-0.003195702904062,
// }

// alpha=0.5, span=8, sps=5, gain=sqrt(sps)
var rrcTaps5 = []float64{
	-0.004519384154389,
	-0.002744505321971,
	0.002187793653660,
	0.006734308458208,
	0.006823188093192,
	0.001355815246317,
	-0.005994389201970,
	-0.008697733303330,
	-0.002410076268276,
	0.010204314627992,
	0.018981413448435,
	0.011949415510291,
	-0.015182045838927,
	-0.051615756197679,
	-0.072094910038768,
	-0.047453533621088,
	0.039168634270669,
	0.179164496628150,
	0.336694345124862,
	0.461088271869920,
	0.508340710642860,
	0.461088271869920,
	0.336694345124862,
	0.179164496628150,
	0.039168634270669,
	-0.047453533621088,
	-0.072094910038768,
	-0.051615756197679,
	-0.015182045838927,
	0.011949415510291,
	0.018981413448435,
	0.010204314627992,
	-0.002410076268276,
	-0.008697733303330,
	-0.005994389201970,
	0.001355815246317,
	0.006823188093192,
	0.006734308458208,
	0.002187793653660,
	-0.002744505321971,
	-0.004519384154389,
}

type Number interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr | ~float32 | ~float64
}

// The receive stages below and in sx1255_dsp.go each turn a block of samples
// into a block of output, carrying their state over from one call to the next,
// so how a signal is divided into blocks doesn't affect the result. The slice
// Process returns belongs to the stage and is overwritten by the next call.

// Filter DC from int8 samples by subtracting a moving average
type DCFilter struct {
	averageCnt float64
	movingAvg  float64
	out        []float64
}

func NewDCFilter(averageCnt int) (*DCFilter, error) {
	if averageCnt < 1 {
		return nil, fmt.Errorf("averageCnt must be greater than zero")
	}
	return &DCFilter{averageCnt: float64(averageCnt)}, nil
}

func (t *DCFilter) Process(samples []float64) []float64 {
	t.out = t.out[:0]
	for _, sample := range samples {
		t.out = append(t.out, sample-t.movingAvg)
		t.movingAvg = (t.movingAvg*(t.averageCnt-1) + sample) / t.averageCnt
	}
	return t.out
}

// scale samples by a factor
type Scaler[T Number] struct {
	factor T
	out    []T
}

func NewScaler[T Number](factor T) *Scaler[T] {
	return &Scaler[T]{factor: factor}
}

func (t *Scaler[T]) Process(samples []T) []T {
	t.out = t.out[:0]
	for _, sample := range samples {
		t.out = append(t.out, sample*t.factor)
	}
	return t.out
}

// Transform samples to float32 symbols by RRC filtering them
type SampleToSymbol struct { // Make this generic in the future?
	delay        []float64 // circular delay line, length = len(rrcTaps)
	delayIdx     int       // write position, which holds the oldest sample
	rrcTaps      []float64
	scalingCoeff float64
	out          []float32
}

func NewSampleToSymbol(rrcTaps []float64, scalingCoeff float64) *SampleToSymbol {
	return &SampleToSymbol{
		delay:        make([]float64, len(rrcTaps)),
		rrcTaps:      rrcTaps,
		scalingCoeff: scalingCoeff,
	}
}

func (t *SampleToSymbol) Process(samples []float64) []float32 {
	t.out = t.out[:0]
	for _, sample := range samples {
		t.delay[t.delayIdx] = sample
		t.delayIdx = (t.delayIdx + 1) % len(t.delay)

		var symbol float64
		idx := t.delayIdx
		for _, tap := range t.rrcTaps {
			symbol += tap * t.delay[idx]
			idx++
			if idx == len(t.delay) {
				idx = 0
			}
		}
		symbol *= t.scalingCoeff
		t.out = append(t.out, float32(symbol))
	}
	return t.out
}

// Transform float32 symbols to int8 samples
type SymbolToSample struct {
	last             *ring.Ring //length of this has to match RRC filter's length
	rrcTaps          []float64
	scalingCoeff     float32
	phaseInvert      bool
	samplesPerSymbol int
}

func NewSymbolToSample(rrcTaps []float64, scalingCoeff float32, phaseInvert bool, samplesPerSymbol int) SymbolToSample {
	ret := SymbolToSample{
		last:             ring.New(len(rrcTaps)),
		rrcTaps:          rrcTaps,
		scalingCoeff:     scalingCoeff,
		phaseInvert:      phaseInvert,
		samplesPerSymbol: samplesPerSymbol,
	}
	for range rrcTaps {
		ret.last.Value = float32(0)
		ret.last = ret.last.Next()
	}
	return ret
}

func (t *SymbolToSample) Transform(symbols []m17.Symbol) []byte {
	ret := make([]byte, len(symbols)*t.samplesPerSymbol)
	for i, symbol := range symbols {
		for j := 0; j < t.samplesPerSymbol; j++ {
			if j == 0 {
				if t.phaseInvert {
					t.last.Value = -float32(symbol)
				} else {
					t.last.Value = float32(symbol)
				}
			} else {
				t.last.Value = float32(0)
			}
			t.last = t.last.Next()
			var acc float32
			k := 0
			t.last.Do(func(p any) {
				f := p.(float32)
				acc += float32(t.rrcTaps[k]) * f
				k++
			})
			ret[i*t.samplesPerSymbol+j] = byte(acc * t.scalingCoeff)
		}
	}
	return ret
}

// Downsample a stream by returning one out of each N values
type Downsampler[T any] struct {
	factor int
	offset int
	count  int
	out    []T
}

func NewDownsampler[T any](factor int, offset int) (*Downsampler[T], error) {
	if offset < 0 || offset >= factor {
		return nil, fmt.Errorf("offset must be between 0 and %d", factor)
	}
	return &Downsampler[T]{factor: factor, offset: offset}, nil
}

func (t *Downsampler[T]) Process(samples []T) []T {
	t.out = t.out[:0]
	for _, sample := range samples {
		if t.count%t.factor == t.offset {
			t.out = append(t.out, sample)
			t.count = t.offset
		}
		t.count++
	}
	return t.out
}

// IIRFilter represents a simple first-order IIR filter
type IIRFilter struct {
	b   []float64
	a   []float64
	x   []float64
	y   []float64
	out []float64
}

// NewIIRFilter initializes and returns a new IIR filter
func NewIIRFilter(b, a []float64) *IIRFilter {
	return &IIRFilter{
		b: b,
		a: a,
		x: make([]float64, len(b)),
		y: make([]float64, len(a)),
	}
}

// Process runs samples through the filter
func (f *IIRFilter) Process(samples []float64) []float64 {
	f.out = f.out[:0]
	for _, xn := range samples {
		// Shift previous samples
		copy(f.x[1:], f.x[:len(f.x)-1])
		copy(f.y[1:], f.y[:len(f.y)-1])

		// Insert current input
		f.x[0] = xn

		// Compute output
		yn := f.b[0]*f.x[0] + f.b[1]*f.x[1] - f.a[1]*f.y[1]

		// Store output
		f.y[0] = yn

		f.out = append(f.out, yn)
	}
	return f.out
}

// func main() {
//     // Filter coefficients
//     b := []float64{2.8233128196365653, -1.0349763850514728}
//     a := []float64{1.0, 0.7883364345850924}

//     filter := NewIIRFilter(b, a)

//     // Example input signal (impulse)
//     input := []float64{1, 0, 0, 0, 0, 0, 0, 0, 0, 0}

//     for i, x := range input {
//         y := filter.Process(x)
//         fmt.Printf("y[%d] = %f\n", i, y)
//     }
// }
