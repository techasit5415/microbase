import { apiRequest } from './client.ts';
import type { RecordRow } from '#lib/api/types.ts';

export function createSuperuser(email: string, password: string): Promise<RecordRow> {
	return apiRequest<RecordRow>('/api/superusers', {
		method: 'POST',
		body: JSON.stringify({ email, password })
	});
}

export function deleteSuperuser(id: number | string): Promise<{ deleted: number | string }> {
	return apiRequest<{ deleted: number }>(`/api/superusers/${id}`, { method: 'DELETE' });
}

export function updateSuperuser(
	id: number | string,
	payload: { email: string; password?: string }
): Promise<RecordRow> {
	return apiRequest<RecordRow>(`/api/superusers/${id}`, {
		method: 'PATCH',
		body: JSON.stringify(payload)
	});
}
