package probe

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"math"
)

// probeMP4 is a one-second 64x64 H.264 clip (4 frames of a test pattern),
// small enough to send inline.
//
//go:embed samples/probe.mp4
var probeMP4 []byte

// mediaRequests are the multimodal probe requests: each sends a tiny
// inline sample in the canonical (OpenAI chat) form, which the dialect
// translates like real traffic.
var mediaRequests = map[Item]string{
	Image: mediaRequest("Name the two colors in this image.",
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,`+base64.StdEncoding.EncodeToString(probePNG())+`"}}`),
	Audio: mediaRequest("Describe this sound in a few words.",
		`{"type":"input_audio","input_audio":{"format":"wav","data":"`+base64.StdEncoding.EncodeToString(probeWAV())+`"}}`),
	Video: mediaRequest("Describe this video in a few words.",
		`{"type":"video_url","video_url":{"url":"data:video/mp4;base64,`+base64.StdEncoding.EncodeToString(probeMP4)+`"}}`),
}

func mediaRequest(question, part string) string {
	return `{"messages":[{"role":"user","content":[{"type":"text","text":"` + question + `"},` + part + `]}],"max_tokens":16}`
}

// probePNG is a 32x32 image, red on the left and blue on the right.
func probePNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 32; x++ {
			c := color.RGBA{R: 220, G: 40, B: 40, A: 255}
			if x >= 16 {
				c = color.RGBA{R: 40, G: 80, B: 220, A: 255}
			}
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// probeWAV is half a second of a 440 Hz tone: 16 kHz, 16-bit mono PCM.
func probeWAV() []byte {
	const rate, samples = 16000, 8000
	var pcm bytes.Buffer
	for i := 0; i < samples; i++ {
		v := int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rate))
		_ = binary.Write(&pcm, binary.LittleEndian, v)
	}
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + pcm.Len()))
	b.WriteString("WAVEfmt ")
	w(uint32(16))       // fmt chunk size
	w(uint16(1))        // PCM
	w(uint16(1))        // mono
	w(uint32(rate))     // sample rate
	w(uint32(rate * 2)) // byte rate
	w(uint16(2))        // block align
	w(uint16(16))       // bits per sample
	b.WriteString("data")
	w(uint32(pcm.Len()))
	b.Write(pcm.Bytes())
	return b.Bytes()
}
