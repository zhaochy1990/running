package api

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	maxPaceSegments   = 10
	minPaceDistanceKM = 0.001
	maxPaceDistanceKM = 9999
	maxSegmentEndKM   = 100
)

type paceCalculation struct {
	Mode     string        `json:"mode"`
	Distance *string       `json:"distance,omitempty"`
	Time     *string       `json:"time,omitempty"`
	Pace     *string       `json:"pace,omitempty"`
	Segments []paceSegment `json:"segments,omitempty"`
}

type paceSegment struct {
	End     string  `json:"end"`
	Pace    string  `json:"pace"`
	Terrain *string `json:"terrain,omitempty"`
	Note    *string `json:"note,omitempty"`
}

func (c paceCalculation) valid() bool {
	if c.Mode == "segment" {
		return c.Distance == nil && c.Time == nil && c.Pace == nil && validPaceSegments(c.Segments)
	}
	if c.Distance == nil || c.Time == nil || c.Pace == nil || c.Segments != nil {
		return false
	}
	distance := parsePaceDistance(*c.Distance)
	seconds := parsePaceDuration(*c.Time)
	pace := parsePaceSeconds(*c.Pace)
	switch c.Mode {
	case "pace":
		return distance > 0 && seconds > 0
	case "time":
		return distance > 0 && pace > 0
	case "distance":
		if seconds == 0 || pace == 0 {
			return false
		}
		km := float64(seconds) / float64(pace)
		return km >= minPaceDistanceKM && km <= maxPaceDistanceKM
	default:
		return false
	}
}

func validPaceSegments(segments []paceSegment) bool {
	if len(segments) == 0 || len(segments) > maxPaceSegments {
		return false
	}
	var previousEnd float64
	for _, segment := range segments {
		end := parsePaceDistance(segment.End)
		if end <= previousEnd || end > maxSegmentEndKM || parsePaceSeconds(segment.Pace) == 0 {
			return false
		}
		previousEnd = end
	}
	return true
}

var (
	paceDistancePattern = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9]{1,6})?$`)
	paceDurationPattern = regexp.MustCompile(`^([0-9]{1,2}):([0-5][0-9])(:([0-5][0-9]))?$`)
	paceSecondsPattern  = regexp.MustCompile(`^([0-9]{1,2}):([0-5][0-9])(/[\t\n\v\f\r \p{Zs}\x{2028}\x{2029}\x{FEFF}]*km)?$`)
)

func parsePaceDistance(value string) float64 {
	value = trimPaceInput(value)
	if !paceDistancePattern.MatchString(value) {
		return 0
	}
	km, _ := strconv.ParseFloat(value, 64)
	if km < minPaceDistanceKM || km > maxPaceDistanceKM {
		return 0
	}
	return km
}

func parsePaceDuration(value string) int {
	parts := paceDurationPattern.FindStringSubmatch(trimPaceInput(value))
	if parts == nil {
		return 0
	}
	hours, _ := strconv.Atoi(parts[1])
	minutes, _ := strconv.Atoi(parts[2])
	seconds, _ := strconv.Atoi(parts[4])
	return hours*3600 + minutes*60 + seconds
}

func parsePaceSeconds(value string) int {
	parts := paceSecondsPattern.FindStringSubmatch(trimPaceInput(value))
	if parts == nil {
		return 0
	}
	minutes, _ := strconv.Atoi(parts[1])
	seconds, _ := strconv.Atoi(parts[2])
	return minutes*60 + seconds
}

func trimPaceInput(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		return (unicode.IsSpace(r) && r != '\u0085') || r == '\ufeff'
	})
}
