package api

import (
	"encoding/json"
	"strings"

	"github.com/zhaochy1990/stride/internal/apifmt"
	"github.com/zhaochy1990/stride/internal/storage"
)

type coachActivityDTO struct {
	UserID                string          `json:"userId"`
	LabelID               string          `json:"labelId"`
	Name                  *string         `json:"name"`
	SportName             *string         `json:"sportName"`
	Sport                 *string         `json:"sport"`
	Date                  string          `json:"date"`
	DistanceM             *float64        `json:"distanceM"`
	DurationS             *float64        `json:"durationS"`
	AvgPaceSKm            *float64        `json:"avgPaceSKm"`
	BestKmPace            *float64        `json:"bestKmPace"`
	MaxPace               *float64        `json:"maxPace"`
	AvgHR                 *int            `json:"avgHr"`
	MaxHR                 *int            `json:"maxHr"`
	AvgCadence            *int            `json:"avgCadence"`
	MaxCadence            *int            `json:"maxCadence"`
	AvgPower              *int            `json:"avgPower"`
	MaxPower              *int            `json:"maxPower"`
	AvgStepLenCm          *float64        `json:"avgStepLenCm"`
	AscentM               *float64        `json:"ascentM"`
	DescentM              *float64        `json:"descentM"`
	StrideDose            *float64        `json:"strideDose"`
	StrideSessionClass    *string         `json:"strideSessionClass"`
	StrideSessionSubtype  *string         `json:"strideSessionSubtype"`
	StrideHasRITWork      *bool           `json:"strideHasRitWork,omitempty"`
	Temperature           *float64        `json:"temperature"`
	Humidity              *float64        `json:"humidity"`
	FeelsLike             *float64        `json:"feelsLike"`
	WindSpeed             *float64        `json:"windSpeed"`
	SportNote             *string         `json:"sportNote"`
	IsStrength            bool            `json:"isStrength,omitempty"`
	Feel                  *float64        `json:"feel"`
	FeelNote              *string         `json:"feelNote"`
	VerticalOscillationMm *float64        `json:"verticalOscillationMm"`
	GroundContactTimeMs   *float64        `json:"groundContactTimeMs"`
	VerticalRatioPct      *float64        `json:"verticalRatioPct"`
	Pauses                json.RawMessage `json:"pauses"`
	Provider              string          `json:"provider"`
	Laps                  []coachLapDTO   `json:"laps"`
	KilometerSplits       []coachLapDTO   `json:"kilometerSplits"`
}

type coachLapDTO struct {
	LapIndex        int      `json:"lapIndex"`
	LapType         string   `json:"lapType"`
	DistanceM       *float64 `json:"distanceM"`
	DurationS       *float64 `json:"durationS"`
	AvgPace         *float64 `json:"avgPace"`
	AdjustedPace    *float64 `json:"adjustedPace"`
	AvgHR           *int     `json:"avgHr"`
	MaxHR           *int     `json:"maxHr"`
	AvgCadence      *int     `json:"avgCadence"`
	AvgPower        *int     `json:"avgPower"`
	AscentM         *float64 `json:"ascentM"`
	DescentM        *float64 `json:"descentM"`
	ExerciseType    *int     `json:"exerciseType"`
	ExerciseNameKey *string  `json:"exerciseNameKey"`
	Mode            *int     `json:"mode"`
}

func toCoachActivity(a *storage.Activity, load *storage.ActivityTrainingLoad, readLaps lapFamilyLoader, kilometers []segmentDTO) (coachActivityDTO, error) {
	strength := isCoachStrength(a)
	laps, err := readLaps("type2")
	if err != nil {
		return coachActivityDTO{}, err
	}
	if !strength && !hasDistanceSplits(laps) {
		laps, err = readLaps("autoKm")
		if err != nil {
			return coachActivityDTO{}, err
		}
		if !hasDistanceSplits(laps) {
			laps = nil
		}
	}
	result := toCoachActivitySummary(a, load)
	result.Laps = make([]coachLapDTO, 0, len(laps))
	result.KilometerSplits = make([]coachLapDTO, 0, len(kilometers))
	for i := range laps {
		lap := &laps[i]
		result.Laps = append(result.Laps, toCoachLap(toLapDTO(lap), lap.Mode, lap.ExerciseType, lap.ExerciseNameKey))
	}
	if !strength {
		for _, lap := range kilometers {
			result.KilometerSplits = append(result.KilometerSplits, toCoachLap(lap.lapDTO, lap.Mode, nil, nil))
		}
	}
	return result, nil
}

func toCoachLap(lap lapDTO, mode, exerciseType *int, exerciseNameKey *string) coachLapDTO {
	return coachLapDTO{
		LapIndex: lap.LapIndex, LapType: lap.LapType, DistanceM: lap.DistanceM, DurationS: lap.DurationS,
		AvgPace: lap.AvgPace, AdjustedPace: lap.AdjustedPace, AvgHR: lap.AvgHR, MaxHR: lap.MaxHR, AvgCadence: lap.AvgCadence,
		AvgPower: lap.AvgPower, AscentM: lap.AscentM, DescentM: lap.DescentM, Mode: mode,
		ExerciseType: exerciseType, ExerciseNameKey: exerciseNameKey,
	}
}

func isCoachStrength(a *storage.Activity) bool {
	return isStrengthActivity(a) || (a.SportName != nil && strings.Contains(strings.ToLower(*a.SportName), "strength"))
}

func toCoachActivitySummary(a *storage.Activity, load *storage.ActivityTrainingLoad) coachActivityDTO {
	result := coachActivityDTO{
		UserID: a.UserID, LabelID: a.LabelID, Date: apifmt.ShanghaiISO(a.Date),
		Name: a.Name, SportName: a.SportName, Sport: a.Sport, IsStrength: isCoachStrength(a),
		DistanceM: a.DistanceM, DurationS: a.DurationS, AvgPaceSKm: a.AvgPaceSKm, BestKmPace: a.BestKmPace, MaxPace: a.MaxPace,
		AvgHR: a.AvgHR, MaxHR: a.MaxHR, AvgCadence: a.AvgCadence, MaxCadence: a.MaxCadence,
		AvgPower: a.AvgPower, MaxPower: a.MaxPower, AvgStepLenCm: a.AvgStepLenCm, AscentM: a.AscentM, DescentM: a.DescentM,
		Temperature: a.Temperature, Humidity: a.Humidity, FeelsLike: a.FeelsLike, WindSpeed: a.WindSpeed,
		SportNote: a.SportNote, Feel: a.Feel, FeelNote: a.FeelNote, Provider: a.Provider,
		VerticalOscillationMm: a.VerticalOscillationMm, GroundContactTimeMs: a.GroundContactTimeMs, VerticalRatioPct: a.VerticalRatioPct,
		Laps: []coachLapDTO{}, KilometerSplits: []coachLapDTO{},
	}
	if load != nil {
		result.StrideDose = load.TrainingDose
		result.StrideSessionClass = load.SessionClass
		result.StrideSessionSubtype = load.SessionSubtype
		result.StrideHasRITWork = load.HasRITWork
	}
	if a.Pauses != nil && json.Valid([]byte(*a.Pauses)) {
		result.Pauses = json.RawMessage(*a.Pauses)
	}
	return result
}
