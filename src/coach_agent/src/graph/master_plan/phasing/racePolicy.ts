import { RACE_DISTANCES_M } from "@stride/contract";
import { type AvailabilityConstraints, isAvailableDay, windowLimitOf } from "./content/schedule/availability.js";
import { raceTimeSecFromVdot } from "./vdot.js";

export const HM_LONG_RUN_MAX_KM = 24;
export const HM_TAPER_LONG_RUN_MAX_KM = 15;
export const HM_SPECIFIC_MAX_KM = 10;

/** HM race weeks include Monday itself. Legacy FM calendar behavior is retained. */
export function runwayWeeks(monday: string, raceDate: string, distance: "FM" | "HM", includeRaceMonday = false): number {
  const days = (Date.parse(`${raceDate}T00:00:00Z`) - Date.parse(`${monday}T00:00:00Z`)) / 86400000;
  return distance === "HM" || includeRaceMonday ? Math.floor(days / 7) + 1 : Math.ceil(days / 7);
}

export function activationWindowOf(raceWeekday: number): number[] {
  return [5, 4, 3, 2].map((offset) => raceWeekday - offset).filter((day) => day >= 0);
}

export const weekdayOf = (date: string) => (new Date(`${date}T00:00:00Z`).getUTCDay() + 6) % 7;

export function allocateDanielsRace(
  race: { date: string; distance?: "FM" | "HM"; travelDay?: "friday" | "saturday" },
  totalKm: number,
  pace: number,
  allowActivation: boolean,
  days: number,
  availability?: AvailabilityConstraints,
) {
  const distance = RACE_DISTANCES_M[race.distance ?? "FM"] / 1000;
  const weekday = weekdayOf(race.date);
  const available = availability?.availableWeekdays ?? null;
  const travelDay = race.distance === "HM" ? null : race.travelDay === "friday" ? 4 : 5;
  const canRun = (day: number) => day >= 0 && day !== travelDay && isAvailableDay(available, day);
  const capacity = (day: number) => ((windowLimitOf(availability, day) ?? Infinity) * 60) / pace;
  let remaining = Math.max(0, totalKm - distance);
  const warmupCooldownKm = 1500 / pace;
  const bodyKm = Math.min(4, remaining - warmupCooldownKm);
  const activationDay =
    allowActivation && days >= 2 && weekday >= 3 && bodyKm >= 2
      ? activationWindowOf(weekday).find((day) => canRun(day) && capacity(day) + 1e-6 >= warmupCooldownKm + bodyKm)
      : undefined;
  const activation = activationDay == null ? null : { weekday: activationDay, bodyKm };
  if (activation) remaining -= warmupCooldownKm + bodyKm;
  const shakes: { weekday: number; minutes: number }[] = [];
  const slots = days - 1 - Number(activation != null);
  for (let day = weekday - 1; day >= weekday - 3 && remaining > 0.1 && shakes.length < slots; day--) {
    if (!canRun(day) || day === activationDay) continue;
    const km = Math.min(remaining, 5, capacity(day));
    shakes.push({ weekday: day, minutes: (km * pace) / 60 });
    remaining -= km;
  }
  return { activation, shakes, sumKm: Math.max(distance, totalKm - remaining) };
}

export function halfMarathonTrainingPace(vdot: number, goalPace: number): number {
  return Math.max(goalPace, raceTimeSecFromVdot(RACE_DISTANCES_M.HM, vdot) / (RACE_DISTANCES_M.HM / 1000));
}

/** Race-day mileage is additional to the reduced pre-race training budget. */
export function halfMarathonDailyKm(weeklyKm: number, raceDate: string, daysMax = 7): number {
  const weekday = weekdayOf(raceDate);
  const days = Math.min(weekday, Math.max(0, daysMax - 1));
  return weekday < 2 ? 0 : Math.min(weeklyKm * 0.25, days * 5);
}

/** Fallback quality work follows the phase's primary training stimulus. */
export function halfMarathonQualityType(phase: string, week: number, index = 0): "R" | "I" | "T" | "M" {
  if (phase === "early_quality") return "R";
  if (phase === "transition_quality") return week % 2 === 0 ? "I" : "T";
  return (week + index) % 2 === 0 ? "T" : "M";
}
