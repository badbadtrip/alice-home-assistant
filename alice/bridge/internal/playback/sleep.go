package playback

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	sleepCancelRe = regexp.MustCompile(`^(?:отмени|удали|убери|сбрось|выключи|отключи) (?:таймер сна|сон|выключение музыки)$`)
	sleepStatusRe = regexp.MustCompile(`^(?:сколько осталось(?: до выключения(?: музыки)?)?|статус таймера сна|когда выключится музыка|таймер сна)$`)
	sleepSetRe    = regexp.MustCompile(`^(?:(?:выключи|останови|отключи|поставь на паузу) (?:музыку|воспроизведение|звук|песню|трек) через|поставь таймер сна на|таймер сна на|установи таймер сна на) (.+)$`)
)

var russianNumbers = map[string]int{
	"один": 1, "одна": 1, "одну": 1, "два": 2, "две": 2, "три": 3, "четыре": 4,
	"пять": 5, "шесть": 6, "семь": 7, "восемь": 8, "девять": 9, "десять": 10,
	"одиннадцать": 11, "двенадцать": 12, "тринадцать": 13, "четырнадцать": 14, "пятнадцать": 15,
	"шестнадцать": 16, "семнадцать": 17, "восемнадцать": 18, "девятнадцать": 19, "двадцать": 20,
	"тридцать": 30, "сорок": 40, "пятьдесят": 50, "шестьдесят": 60,
}

// ParseSleepTimer recognizes voice commands to set, cancel or inspect a sleep timer.
func ParseSleepTimer(text string) (duration time.Duration, cancel bool, status bool, ok bool) {
	norm := normalize(text)
	if sleepCancelRe.MatchString(norm) {
		return 0, true, false, true
	}
	if sleepStatusRe.MatchString(norm) {
		return 0, false, true, true
	}
	m := sleepSetRe.FindStringSubmatch(norm)
	if m == nil {
		return 0, false, false, false
	}
	d, parsed := parseRussianDuration(m[1])
	if !parsed || d <= 0 {
		return 0, false, false, false
	}
	return d, false, false, true
}

func parseRussianDuration(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "полчаса":
		return 30 * time.Minute, true
	case "полтора часа":
		return 90 * time.Minute, true
	case "час":
		return time.Hour, true
	case "минуту", "минута":
		return time.Minute, true
	}
	words := strings.Fields(raw)
	if len(words) == 0 {
		return 0, false
	}
	var total time.Duration
	i := 0
	for i < len(words) {
		val, consumed, ok := parseNumberWords(words[i:])
		if !ok {
			if words[i] == "полчаса" {
				total += 30 * time.Minute
				i++
				continue
			}
			if words[i] == "час" {
				total += time.Hour
				i++
				continue
			}
			return 0, false
		}
		i += consumed
		unit := time.Minute
		if i < len(words) {
			switch {
			case strings.HasPrefix(words[i], "секунд"):
				unit = time.Second
				i++
			case strings.HasPrefix(words[i], "минут"):
				unit = time.Minute
				i++
			case strings.HasPrefix(words[i], "час"):
				unit = time.Hour
				i++
			}
		}
		total += time.Duration(val) * unit
	}
	return total, total > 0
}

func parseNumberWords(words []string) (int, int, bool) {
	if len(words) == 0 {
		return 0, 0, false
	}
	if n, err := strconv.Atoi(words[0]); err == nil && n > 0 {
		return n, 1, true
	}
	first, ok := russianNumbers[words[0]]
	if !ok {
		return 0, 0, false
	}
	if first >= 20 && len(words) > 1 {
		if second, ok2 := russianNumbers[words[1]]; ok2 && second < 10 {
			return first + second, 2, true
		}
	}
	return first, 1, true
}
