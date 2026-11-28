export const ADMIN_TOKEN_KEY = 'microbase-admin-token';
export const AUTH_EXPIRED_EVENT = 'microbase:auth-expired';
export const CSRF_HEADER = { 'X-Requested-With': 'Microbase' } as const;

/** Shared HTTP JSON client for Microbase API endpoints (uses HttpOnly SameSite=Strict admin session cookie). */
export async function apiRequest<T>(url: string, init?: RequestInit): Promise<T> {
	const headers: Record<string, string> = {
		'Content-Type': 'application/json',
		...CSRF_HEADER
	};

	const res = await fetch(url, {
		credentials: 'same-origin',
		...init,
		headers: { ...headers, ...(init?.headers as Record<string, string> | undefined) }
	});
	let data: Record<string, unknown> | null = null;
	try {
		data = await res.json();
	} catch {
		data = null;
	}
	if (!res.ok) {
		if (
			res.status === 401 &&
			typeof window !== 'undefined' &&
			!url.includes('/api/superusers/login') &&
			!url.includes('/api/superusers/setup') &&
			!url.includes('/api/superusers/status')
		) {
			localStorage.removeItem(ADMIN_TOKEN_KEY);
			window.dispatchEvent(new CustomEvent(AUTH_EXPIRED_EVENT));
		}
		const msg = typeof data?.message === 'string' ? data.message : `HTTP ${res.status}`;
		throw new Error(msg);
	}
	return data as T;
}
