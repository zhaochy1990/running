import { http } from './request';
import { WECHAT_FRIEND_CHANNEL } from '../utils/friendInvitation';

interface InvitationSummary {
  code?: string;
  successful_invites: number;
  reward_points: number;
}

interface InvitationValidation {
  valid: boolean;
}

interface InvitationAcceptance extends InvitationValidation {
  invitation_token?: string;
  expires_at?: string;
}

export function getInvitationSummary(): Promise<InvitationSummary> {
  return http.get<InvitationSummary>('/api/users/me/invitations');
}

export function issueFriendInvitationCode(): Promise<{ code: string }> {
  return http.post<{ code: string }>('/api/users/me/invitations/code', {});
}

export function validateFriendInvitation(code: string): Promise<InvitationValidation> {
  return http.post<InvitationValidation>('/api/public/invitations/validate', { channel: WECHAT_FRIEND_CHANNEL, code }, { auth: false });
}

export function acceptFriendInvitation(code: string): Promise<InvitationAcceptance> {
  return http.post<InvitationAcceptance>('/api/public/invitations/accept', { channel: WECHAT_FRIEND_CHANNEL, code }, { auth: false });
}
