package handlers

import (
	"context"
	"io"
	"log"
	"strings"
	"testing"

	"github.com/skrashevich/station-airplay/audio"
	"github.com/skrashevich/station-airplay/globals"
	"github.com/skrashevich/station-airplay/homekit"
	"github.com/skrashevich/station-airplay/rtsp"
)

func volumeHandler(t *testing.T, hooked *[]float64, speaker float64) *Rstp {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p := &audio.Player{Context: ctx, Logger: log.New(io.Discard, "", 0)}
	p.SetVolume(0)
	if hooked != nil {
		p.SenderVolume = func(db float64) bool { *hooked = append(*hooked, db); return true }
		p.SpeakerVolume = func() (float64, bool) { return speaker, true }
	}
	return &Rstp{logger: p.Logger, streams: map[string]*audio.Server{"s": audio.NewServer(p)}, player: p}
}

func TestSenderSliderGoesToTheSpeaker(t *testing.T) {
	var hooked []float64
	r := volumeHandler(t, &hooked, -15)
	resp, err := r.OnSetParameterWeb(&rtsp.Request{Body: []byte("volume: -12.000000\r\n")})
	if err != nil || resp.StatusCode != rtsp.StatusOK {
		t.Fatal(resp, err)
	}
	if len(hooked) != 1 || hooked[0] != -12 || r.volume != -12 {
		t.Fatalf("hook %v volume %v", hooked, r.volume)
	}
	get, _ := r.OnGetParameterWeb(&rtsp.Request{})
	if !strings.Contains(string(get.Body), "volume: -15.000000") {
		t.Fatalf("the sender starts from the speaker's volume: %q", get.Body)
	}
}

func TestWithoutHooksTheSliderStaysLocal(t *testing.T) {
	r := volumeHandler(t, nil, 0)
	if _, err := r.OnSetParameterWeb(&rtsp.Request{Body: []byte("volume: -12.000000\r\n")}); err != nil {
		t.Fatal(err)
	}
	get, _ := r.OnGetParameterWeb(&rtsp.Request{})
	if !strings.Contains(string(get.Body), "volume: -12.000000") {
		t.Fatalf("upstream behaviour changed: %q", get.Body)
	}
}

func dmapTag(tag string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	copy(out[:4], tag)
	out[4] = byte(len(payload) >> 24)
	out[5] = byte(len(payload) >> 16)
	out[6] = byte(len(payload) >> 8)
	out[7] = byte(len(payload))
	copy(out[8:], payload)
	return out
}

func TestSetParameterParsesDMAPCoverAndProgress(t *testing.T) {
	r := volumeHandler(t, nil, 0)
	var inner []byte
	inner = append(inner, dmapTag("minm", []byte("Группа крови"))...)
	inner = append(inner, dmapTag("asar", []byte("Кино"))...)
	inner = append(inner, dmapTag("asal", []byte("Группа крови (альбом)"))...)
	dmap := dmapTag("mlit", inner)

	resp, err := r.OnSetParameterWeb(&rtsp.Request{
		Header: rtsp.Header{"Content-Type": {"application/x-dmap-tagged"}},
		Body:   dmap,
	})
	if err != nil || resp.StatusCode != rtsp.StatusOK {
		t.Fatalf("dmap status=%v err=%v", resp, err)
	}

	resp, err = r.OnSetParameterWeb(&rtsp.Request{
		Header: rtsp.Header{"Content-Type": {"image/jpeg"}},
		Body:   []byte{0xff, 0xd8, 0xff, 0xd9},
	})
	if err != nil || resp.StatusCode != rtsp.StatusOK {
		t.Fatalf("cover status=%v err=%v", resp, err)
	}

	resp, err = r.OnSetParameterWeb(&rtsp.Request{
		Header: rtsp.Header{"Content-Type": {"text/parameters"}},
		Body:   []byte("progress: 44100/88200/264600\r\n"),
	})
	if err != nil || resp.StatusCode != rtsp.StatusOK {
		t.Fatalf("progress status=%v err=%v", resp, err)
	}

	r.player.SetSender("iPhone Ивана")
	meta := r.player.Metadata()
	if meta.Title != "Группа крови" || meta.Artist != "Кино" || meta.Album != "Группа крови (альбом)" || meta.Sender != "iPhone Ивана" {
		t.Fatalf("unexpected metadata: %+v", meta)
	}
	if meta.PositionMS != 1000 || meta.DurationMS != 5000 {
		t.Fatalf("unexpected progress: pos=%d dur=%d", meta.PositionMS, meta.DurationMS)
	}
	ct, cover := r.player.Cover()
	if ct != "image/jpeg" || len(cover) != 4 || meta.CoverHash == "" {
		t.Fatalf("unexpected cover: ct=%q len=%d hash=%q", ct, len(cover), meta.CoverHash)
	}
}

func TestGetInfoAdvertisesDiscreteVolumeWhenSpeakerHooksActive(t *testing.T) {
	acc := homekit.NewAccessory("AA:BB:CC:DD:EE:FF", "11111111-1111-1111-1111-111111111111", globals.NewFeatures(), make([]byte, 32))
	var hooked []float64
	withHooks := volumeHandler(t, &hooked, -15)
	withHooks.accessory = acc
	resp, err := withHooks.OnGetInfo(&rtsp.Request{})
	if err != nil || resp.StatusCode != rtsp.StatusOK {
		t.Fatalf("OnGetInfo with hooks: resp=%v err=%v", resp, err)
	}
	if !strings.Contains(string(resp.Body), "volumeControlType") {
		t.Fatalf("expected volumeControlType in /info plist when speaker hooks active")
	}

	withoutHooks := volumeHandler(t, nil, 0)
	withoutHooks.accessory = acc
	resp2, err := withoutHooks.OnGetInfo(&rtsp.Request{})
	if err != nil || resp2.StatusCode != rtsp.StatusOK {
		t.Fatalf("OnGetInfo without hooks: resp=%v err=%v", resp2, err)
	}
	if strings.Contains(string(resp2.Body), "volumeControlType") {
		t.Fatalf("unexpected volumeControlType in /info plist without speaker hooks")
	}
}
