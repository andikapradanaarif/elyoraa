/**
 * Session token storage.
 *
 * The console issues opaque server-side sessions with a 7-day expiry, so the
 * token lives in localStorage — a reload reuses it until it expires or the
 * server revokes it on logout.
 */

const STORAGE_KEY = "elyoraa.admin.token";

export interface Member {
	id: number;
	email: string;
	role: string;
	invited_by: string;
	created_at: string;
	pin_set: boolean;
}

const MEMBER_KEY = "elyoraa.admin.member";

export function getToken(): string | undefined {
	return localStorage.getItem(STORAGE_KEY) ?? undefined;
}

export function getMember(): Member | undefined {
	const raw = localStorage.getItem(MEMBER_KEY);
	if (!raw) return undefined;
	try {
		return JSON.parse(raw) as Member;
	} catch {
		return undefined;
	}
}

export function setSession(token: string, member: Member): void {
	localStorage.setItem(STORAGE_KEY, token);
	localStorage.setItem(MEMBER_KEY, JSON.stringify(member));
}

export function clearSession(): void {
	localStorage.removeItem(STORAGE_KEY);
	localStorage.removeItem(MEMBER_KEY);
}

export function hasSession(): boolean {
	return getToken() !== undefined;
}
