// Adapted from goplay2; volume applies only to this receiver's PCM.
package handlers

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"github.com/skrashevich/station-airplay/rtsp"
	"math"
	"strconv"
	"strings"
)

func (r *Rstp) OnGetParameterWeb(req *rtsp.Request) (*rtsp.Response, error) {
	volume := r.currentVolume()
	// Alice patch: with the speaker's volume in charge, the sender starts from it.
	if r.player.SpeakerVolume != nil {
		if db, ok := r.player.SpeakerVolume(); ok {
			volume = db
		}
	}
	return &rtsp.Response{StatusCode: rtsp.StatusOK, Header: rtsp.Header{"Content-Type": {"text/parameters"}}, Body: []byte(fmt.Sprintf("volume: %.6f\r\n", volume))}, nil
}
func (r *Rstp) OnSetParameterWeb(req *rtsp.Request) (*rtsp.Response, error) {
	// Alice patch: parse DMAP track tags, cover artwork and progress alongside volume.
	contentType := ""
	if values := req.Header["Content-Type"]; len(values) > 0 {
		contentType = strings.ToLower(strings.TrimSpace(strings.Split(values[0], ";")[0]))
	}
	if contentType == "application/x-dmap-tagged" {
		title, artist, album := parseDMAPMetadata(req.Body)
		if title != "" || artist != "" || album != "" {
			r.player.SetTrackInfo(title, artist, album)
		}
		return &rtsp.Response{StatusCode: rtsp.StatusOK}, nil
	}
	if strings.HasPrefix(contentType, "image/") {
		r.player.SetCover(contentType, req.Body)
		return &rtsp.Response{StatusCode: rtsp.StatusOK}, nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(req.Body))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "progress:") {
			if posMS, durMS, ok := parseAirPlayProgress(strings.TrimPrefix(line, "progress:")); ok {
				r.player.SetProgress(posMS, durMS)
			}
			continue
		}
		if strings.HasPrefix(line, "volume:") {
			v, err := strconv.ParseFloat(strings.TrimSpace(strings.TrimPrefix(line, "volume:")), 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v > 0 || v < -144 {
				return &rtsp.Response{StatusCode: rtsp.StatusBadRequest}, nil
			}
			if len(r.streams) == 0 {
				return &rtsp.Response{StatusCode: rtsp.StatusMethodNotValidInThisState}, nil
			}
			r.volume = v
			gain := v
			// Alice patch: the speaker takes the slider; locally only silence.
			if r.player.SenderVolume != nil && r.player.SenderVolume(v) {
				gain = 0
				if v <= -144 {
					gain = -144
				}
			}
			for _, s := range r.streams {
				r.player.SetVolumeFor(s, gain)
			}
		}
	}
	return &rtsp.Response{StatusCode: rtsp.StatusOK}, nil
}

func (r *Rstp) currentVolume() float64 {
	owner := r.player.Current()
	for _, s := range r.streams {
		if s == owner {
			return r.player.Volume()
		}
	}
	return r.volume
}

var dmapContainers = map[string]bool{
	"mlit": true, "msrv": true, "mlcl": true, "mlog": true, "mupd": true, "avdb": true, "cmst": true,
}

func parseDMAPMetadata(data []byte) (title, artist, album string) {
	var walk func([]byte)
	walk = func(b []byte) {
		for len(b) >= 8 {
			tag := string(b[:4])
			size := int(binary.BigEndian.Uint32(b[4:8]))
			b = b[8:]
			if size < 0 || size > len(b) {
				return
			}
			val := b[:size]
			b = b[size:]
			if dmapContainers[tag] {
				walk(val)
				continue
			}
			switch tag {
			case "minm":
				title = string(val)
			case "asar":
				artist = string(val)
			case "asal":
				album = string(val)
			}
		}
	}
	walk(data)
	return title, artist, album
}

func parseAirPlayProgress(raw string) (posMS, durMS int64, ok bool) {
	parts := strings.Split(strings.TrimSpace(raw), "/")
	if len(parts) != 3 {
		return 0, 0, false
	}
	start, err1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 64)
	curr, err2 := strconv.ParseUint(strings.TrimSpace(parts[1]), 10, 64)
	end, err3 := strconv.ParseUint(strings.TrimSpace(parts[2]), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, false
	}
	const sampleRate = 44100
	if curr >= start {
		posMS = int64((curr - start) * 1000 / sampleRate)
	}
	if end >= start {
		durMS = int64((end - start) * 1000 / sampleRate)
	}
	return posMS, durMS, true
}
