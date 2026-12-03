import { http } from './request';
import type { Calculation } from '../utils/paceCalculator';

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
