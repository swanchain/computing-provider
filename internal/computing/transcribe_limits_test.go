package computing

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// wavFile builds a mono 8-bit PCM WAV with the given header rate and data size.
func wavFile(rate uint32, dataBytes int) []byte {
	b := make([]byte, 44+dataBytes)
	copy(b[0:], "RIFF")
	binary.LittleEndian.PutUint32(b[4:], uint32(36+dataBytes))
	copy(b[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(b[16:], 16)
	binary.LittleEndian.PutUint16(b[20:], 1) // PCM
	binary.LittleEndian.PutUint16(b[22:], 1) // mono
	binary.LittleEndian.PutUint32(b[24:], rate)
	binary.LittleEndian.PutUint32(b[28:], rate)
	binary.LittleEndian.PutUint16(b[32:], 1)
	binary.LittleEndian.PutUint16(b[34:], 8)
	copy(b[36:], "data")
	binary.LittleEndian.PutUint32(b[40:], uint32(dataBytes))
	for i := 44; i < len(b); i++ {
		b[i] = 128
	}
	return b
}

// A header declaring a tiny sample rate used to be resampled up to 24 kHz
// with no bound: 4 KB at 1 Hz became 192 MB, and a full-size upload asked
// for more memory than any machine has, which ends the process.
func TestDecodeWAVRefusesImplausibleRates(t *testing.T) {
	for _, rate := range []uint32{1, 100, 7999, 384001} {
		_, err := decodeWAV(wavFile(rate, 4000))
		if err == nil || !strings.Contains(err.Error(), "sample rate") {
			t.Errorf("rate %d: err = %v, want a sample-rate refusal", rate, err)
		}
	}
}

func TestDecodeWAVRefusesOverLongAudio(t *testing.T) {
	// 8 kHz 8-bit mono: one byte per sample, so this is just over the limit.
	n := (maxTranscriptionSeconds + 2) * 8000
	if _, err := decodeWAV(wavFile(8000, n)); !errors.Is(err, errAudioTooLong) {
		t.Fatalf("err = %v, want errAudioTooLong", err)
	}
}

func TestDecodeWAVOrdinaryFile(t *testing.T) {
	pcm, err := decodeWAV(wavFile(16000, 16000)) // one second
	if err != nil {
		t.Fatal(err)
	}
	if want := realtimeSampleRate * 2; len(pcm) != want {
		t.Fatalf("len = %d, want %d (one second at 24 kHz, 16-bit)", len(pcm), want)
	}
}

func TestCappedBufferStopsAtLimit(t *testing.T) {
	c := &cappedBuffer{limit: 10}
	if _, err := c.Write(make([]byte, 8)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(make([]byte, 3)); !errors.Is(err, errAudioTooLong) || !c.over || c.buf.Len() != 8 {
		t.Fatalf("err=%v over=%v len=%d", err, c.over, c.buf.Len())
	}
}
