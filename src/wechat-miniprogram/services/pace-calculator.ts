import { http } from './request';
import type { Calculation } from '../utils/paceCalculator';

export interface PaceRaceTemplate {
  key: string;
  name: string;
  distance_km: number;
  difficulty: string;
  terrain: string;
  description: string;
  segments: {
    start_km: number;
    end_km: number;
    pace_delta_seconds: number;
    terrain: string;
    note: string;
  }[];
}

export async function fetchPaceRaceTemplates(): Promise<PaceRaceTemplate[]> {
  const { templates } = await http.get<{ templates: PaceRaceTemplate[] }>(
    '/api/pace-calculator/race-templates',
    { auth: false },
  );
  return templates;
}


const FAVORITES_PATH = '/api/users/me/pace-calculator/favorites';
const FAVORITES_REQUEST_OPTIONS = { redirectOnSessionExpiry: false, privateBody: true };

export interface PaceFavoriteInput {
  name: string;
  calculation: Calculation;
}

export interface PaceFavorite extends PaceFavoriteInput {
  id: string;
  created_at: string;
}

export async function fetchPaceFavorites(): Promise<PaceFavorite[]> {
  const { favorites } = await http.get<{ favorites: PaceFavorite[] }>(FAVORITES_PATH, FAVORITES_REQUEST_OPTIONS);
  return favorites;
}

export function createPaceFavorite({ name, calculation }: PaceFavoriteInput): Promise<PaceFavorite> {
  return http.post<PaceFavorite>(FAVORITES_PATH, { name, calculation }, FAVORITES_REQUEST_OPTIONS);
}

export function deletePaceFavorite(id: string): Promise<void> {
  return http.delete<void>(`${FAVORITES_PATH}/${encodeURIComponent(id)}`, FAVORITES_REQUEST_OPTIONS);
}
