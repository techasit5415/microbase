<script lang="ts">
	import { untrack } from 'svelte';
	import { cubicOut } from 'svelte/easing';
	import { slide } from 'svelte/transition';
	import JsonHighlight from '#lib/components/ui/JsonHighlight.svelte';
	import {
		Braces,
		Copy,
		MoreHorizontal,
		Trash2,
		Calendar,
		CloudUpload,
		Eye,
		EyeOff,
		FileImage,
		Hash,
		KeyRound,
		Link2,
		List,
		Lock,
		Mail,
		MapPin,
		PenLine,
		Search,
		Share2,
		Sparkles,
		Type,
		X
	} from '@lucide/svelte';
	import { CSRF_HEADER, apiRequest } from '#lib/api/client.ts';
	import { createRecord, listRecords, updateRecord } from '#lib/api/records.ts';
	import { createSystemRecord, updateSystemRecord } from '#lib/api/system.ts';
	import type { Collection, FieldDef, RecordRow } from '#lib/api/types.ts';
	import { createSuperuser, updateSuperuser } from '#lib/api/users.ts';
	import RelationPickerModal, { type RelationOption } from '#lib/components/records/RelationPickerModal.svelte';
	import Drawer from '#lib/components/ui/Drawer.svelte';
	import Select from '#lib/components/ui/Select.svelte';
	import Switch from '#lib/components/ui/Switch.svelte';
	import { confirmAction } from '#lib/stores/confirm.svelte.ts';
	import { toast } from '#lib/stores/toast.svelte.ts';
	import { buildAndValidateRecordPayload } from '#lib/validation/validators.ts';

	function safeFileHref(value: string): string | undefined {
		try {
			const url = new URL(value, window.location.origin);
			if (url.protocol !== 'https:' && url.protocol !== 'http:') return undefined;
			return url.href;
		} catch { return undefined; }
	}

	interface Props {
		open: boolean;
		collection: Collection;
		editingRecord?: RecordRow | null;
		onClose: () => void;
		onSaved: () => void;
		onDelete?: (id: number | string) => Promise<void> | void;
	}

	let { open, collection, editingRecord = null, onClose, onSaved, onDelete }: Props = $props();

	let recordId = $state('');
	let values = $state<Record<string, string>>({});
	let boolValues = $state<Record<string, boolean>>({});
	let relationOptions = $state<Record<string, RelationOption[]>>({});
	let openRelationPicker = $state<string | null>(null);
	let hoveredRelationTooltip = $state<{
		json: string;
		x: number;
		top?: number;
		bottom?: number;
		pinned?: boolean;
	} | null>(null);

	function showRelTooltip(e: MouseEvent, rec: RecordRow | undefined, pin = false) {
		if (!rec) return;
		const rect = (e.currentTarget as HTMLElement).getBoundingClientRect();
		const clean: Record<string, unknown> = {};
		for (const [k, v] of Object.entries(rec)) {
			if (k === 'password_hash' || k === 'token_key') continue;
			clean[k] = v;
		}
		const spaceBelow = window.innerHeight - rect.bottom;
		const openAbove = spaceBelow < 300 && rect.top > spaceBelow;
		hoveredRelationTooltip = {
			json: JSON.stringify(clean, null, 2),
			x: Math.min(window.innerWidth - 400, Math.max(16, rect.left)),
			top: openAbove ? undefined : Math.max(16, rect.bottom + 8),
			bottom: openAbove ? Math.max(16, window.innerHeight - rect.top + 8) : undefined,
			pinned: pin
		};
	}
	let uploadingField = $state<string | null>(null);
	let dragOverField = $state<string | null>(null);
	let email = $state('');
	let verified = $state(false);
	let emailVisibility = $state(false);
	let password = $state('');
	let confirmPassword = $state('');
	let showPassword = $state(false);
	let changePassword = $state(false);
	let menuOpen = $state(false);
	let errorMsg = $state('');
	let saving = $state(false);
	let initialSnapshot = $state('');
	let invalidFields = $state<Record<string, string>>({});
	let shaking = $state(false);
	let formEl = $state<HTMLFormElement | null>(null);

	function clearFieldError(name: string) {
		if (invalidFields[name]) {
			const next = { ...invalidFields };
			delete next[name];
			invalidFields = next;
		}
	}

	function triggerValidationError(errors: Record<string, string>) {
		invalidFields = errors;
		shaking = false;
		requestAnimationFrame(() => {
			shaking = true;
			const firstKey = Object.keys(errors)[0];
			if (firstKey && formEl) {
				const el = formEl.querySelector<HTMLElement>(`[data-field="${CSS.escape(firstKey)}"]`);
				el?.scrollIntoView({ behavior: 'smooth', block: 'center' });
			}
		});
		const firstMsg = Object.values(errors)[0] || 'Please fill in all required fields.';
		errorMsg = firstMsg;
		toast.error(firstMsg);
	}

	$effect(() => {
		// Automatically clear red highlight once a previously invalid field gets a non-empty value.
		const keys = Object.keys(invalidFields);
		if (keys.length === 0) return;
		let changed = false;
		const next = { ...invalidFields };
		for (const k of keys) {
			if (k === 'email' && email.trim().includes('@')) {
				delete next[k];
				changed = true;
			} else if (k === 'password' && password.length >= 8) {
				delete next[k];
				changed = true;
			} else if (k === 'confirmPassword' && confirmPassword === password && confirmPassword.length > 0) {
				delete next[k];
				changed = true;
			} else if (values[k] && values[k].trim() !== '') {
				delete next[k];
				changed = true;
			}
		}
		if (changed) invalidFields = next;
	});

	let isSuperuser = $derived(collection.name === '_superusers');
	let isEditableSystem = $derived(collection.name === '_authOrigins' || collection.name === '_oauth_accounts');
	let isAuth = $derived(collection.type === 'auth' || isSuperuser);
	let customFields = $derived(
		(collection.fields ?? []).filter(
			(f) =>
				!(
					isAuth &&
					['email', 'password', 'tokenKey', 'token_key', 'verified', 'email_visibility', 'emailVisibility'].includes(
						f.name
					)
				)
		)
	);

	function buildSnapshot(): string {
		return JSON.stringify({
			recordId,
			values,
			boolValues,
			email,
			verified,
			emailVisibility,
			password,
			confirmPassword
		});
	}

	let hasUnsavedChanges = $derived(open && initialSnapshot !== '' && buildSnapshot() !== initialSnapshot);

	async function requestClose() {
		if (hasUnsavedChanges) {
			const discard = await confirmAction({
				title: 'Unsaved changes',
				description: 'You have unsaved changes. Do you really want to close the panel?',
				confirmLabel: 'Discard changes',
				cancelLabel: 'Keep editing',
				destructive: true
			});
			if (!discard) return;
		}
		onClose();
	}

	function extractRowPreview(row: RecordRow): string {
		const preferred = ['title', 'name', 'type', 'email', 'username', 'slug', 'label', 'device_name'];
		for (const k of preferred) {
			const v = row[k];
			if (typeof v === 'string' && v.trim()) return v.trim();
		}
		const skip = new Set(['id', 'created', 'updated', 'created_at', 'updated_at', 'password_hash', 'token_key']);
		for (const [k, v] of Object.entries(row)) {
			if (skip.has(k)) continue;
			if (typeof v === 'string' && v.trim() && v.length <= 80) return v.trim();
		}
		return '';
	}

	function parseRelationIds(raw: string | undefined, maxSelect: number): string[] {
		if (!raw || !raw.trim()) return [];
		const trimmed = raw.trim();
		if (trimmed.startsWith('[')) {
			try {
				const arr = JSON.parse(trimmed);
				if (Array.isArray(arr)) return arr.map((x) => String(x)).filter(Boolean);
			} catch {
				// fall through
			}
		}
		return maxSelect > 1 ? trimmed.split(',').map((s) => s.trim()).filter(Boolean) : [trimmed];
	}

	function formatRelationIds(ids: string[], maxSelect: number): string {
		if (ids.length === 0) return '';
		return maxSelect > 1 ? JSON.stringify(ids) : ids[0];
	}

	async function loadRelationChoices(fields: FieldDef[]) {
		const next: Record<string, RelationOption[]> = {};
		for (const f of fields) {
			if (f.type !== 'relation' || !f.collection_name) continue;
			try {
				const res = await listRecords(f.collection_name, { page: 1, perPage: 100 });
				next[f.name] = (res.items ?? []).map((row) => ({
					id: String(row.id ?? ''),
					preview: extractRowPreview(row),
					record: row
				}));
			} catch {
				next[f.name] = [];
			}
		}
		relationOptions = next;
	}

	$effect(() => {
		if (open) {
			const nextVals: Record<string, string> = {};
			const nextBools: Record<string, boolean> = {};
			for (const f of collection.fields ?? []) {
				const existing = editingRecord ? editingRecord[f.name] : undefined;
				if (f.type === 'boolean') nextBools[f.name] = Boolean(existing);
				else if (existing === null || existing === undefined) nextVals[f.name] = '';
				else if (typeof existing === 'object') nextVals[f.name] = JSON.stringify(existing);
				else nextVals[f.name] = String(existing);
			}
			recordId = editingRecord && editingRecord.id !== undefined ? String(editingRecord.id) : '';
			values = nextVals;
			boolValues = nextBools;
			email = editingRecord && editingRecord.email ? String(editingRecord.email) : '';
			verified = Boolean(editingRecord?.verified);
			emailVisibility = Boolean(editingRecord?.email_visibility);
			password = '';
			confirmPassword = '';
			showPassword = false;
			openRelationPicker = null;
			errorMsg = '';
			invalidFields = {};
			shaking = false;
			hoveredRelationTooltip = null;
			initialSnapshot = untrack(() => buildSnapshot());
			loadRelationChoices(collection.fields ?? []);
		}
	});

	function generateRandomPassword() {
		const chars = 'abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%^&*';
		let out = '';
		const arr = new Uint32Array(16);
		crypto.getRandomValues(arr);
		for (let i = 0; i < arr.length; i++) {
			out += chars[arr[i] % chars.length];
		}
		password = out;
		confirmPassword = out;
		showPassword = true;
		navigator.clipboard?.writeText(out).catch(() => {});
		toast.success('Random password generated & copied to clipboard');
	}

	async function handleFileUpload(fieldName: string, file: File | undefined) {
		if (!file) return;
		uploadingField = fieldName;
		try {
			const form = new FormData();
			form.append('file', file);
			const res = await fetch('/api/files', {
				method: 'POST',
				credentials: 'same-origin',
				headers: CSRF_HEADER,
				body: form
			});
			const json = await res.json();
			if (!res.ok) throw new Error(json?.error?.message || 'File upload failed');
			values = { ...values, [fieldName]: json.data?.url || json.url || '' };
			toast.success(`Uploaded "${file.name}" (${json.data?.backend || 'storage'})`);
		} catch (err) {
			toast.error(err, 'Upload failed');
		} finally {
			uploadingField = null;
		}
	}

	function handleFileDrop(fieldName: string, e: DragEvent) {
		e.preventDefault();
		dragOverField = null;
		const file = e.dataTransfer?.files?.[0];
		if (file) handleFileUpload(fieldName, file);
	}

	function isImageUrl(u: string): boolean {
		return /\.(png|jpe?g|gif|webp|svg)$/i.test(u);
	}

	async function handleSubmit(e: SubmitEvent) {
		e.preventDefault();
		errorMsg = '';
		invalidFields = {};

		// Collect all missing/invalid required fields first so they highlight red & shake together.
		const fieldErrors: Record<string, string> = {};
		if (isAuth) {
			if (!email.trim().includes('@')) {
				fieldErrors.email = 'Please enter a valid email address.';
			}
			if (!editingRecord || password.length > 0) {
				if (password.length < 8) {
					fieldErrors.password = 'Password must be at least 8 characters.';
				}
				if (password !== confirmPassword) {
					fieldErrors.confirmPassword = 'Passwords do not match.';
				}
			}
		}
		if (!isSuperuser) {
			for (const f of customFields) {
				if (f.required && !f.autogenerate_pattern && f.type !== 'autodate' && f.type !== 'boolean') {
					const raw = (values[f.name] ?? '').trim();
					if (!raw) {
						fieldErrors[f.name] = `Field "${f.name}" is required.`;
					}
				}
			}
		}
		if (Object.keys(fieldErrors).length > 0) {
			triggerValidationError(fieldErrors);
			return;
		}

		saving = true;
		try {
			if (isSuperuser) {
				if (editingRecord && (typeof editingRecord.id === 'number' || typeof editingRecord.id === 'string')) {
					await updateSuperuser(editingRecord.id, {
						email: email.trim(),
						password: password || undefined
					});
				} else {
					await createSuperuser(email.trim(), password);
				}
			} else if (isAuth) {
				const { payload: customPayload, error: customErr } = buildAndValidateRecordPayload(
					customFields,
					values,
					boolValues
				);
				if (customErr) {
					errorMsg = customErr;
					toast.error(customErr);
					saving = false;
					return;
				}
				const authPayload = {
						...(customPayload ?? {}),
						email: email.trim(),
						verified,
						email_visibility: emailVisibility,
						password: password || undefined
					};
				if (editingRecord && (typeof editingRecord.id === 'number' || typeof editingRecord.id === 'string')) {
					await updateRecord(collection.name, editingRecord.id, authPayload);
				} else {
					await apiRequest(`/api/collections/${encodeURIComponent(collection.name)}/register`, {
						method: 'POST',
						body: JSON.stringify({ ...authPayload, password })
					});
				}
			} else {
				const { payload, error } = buildAndValidateRecordPayload(
					collection.fields ?? [],
					values,
					boolValues
				);
				if (error || !payload) {
					errorMsg = error ?? 'Invalid record data';
					toast.error(errorMsg);
					saving = false;
					return;
				}
				if (!editingRecord && collection.id_type === 'text' && recordId.trim()) {
					payload.id = recordId.trim();
				}
				if (isEditableSystem) {
					if (editingRecord && (typeof editingRecord.id === 'number' || typeof editingRecord.id === 'string')) {
						await updateSystemRecord(collection.name, editingRecord.id, payload);
					} else {
						await createSystemRecord(collection.name, payload);
					}
				} else if (
					editingRecord &&
					(typeof editingRecord.id === 'number' || typeof editingRecord.id === 'string')
				) {
					await updateRecord(collection.name, editingRecord.id, payload);
				} else {
					await createRecord(collection.name, payload);
				}
			}
			toast.success(
				editingRecord
					? `Updated record #${editingRecord.id}`
					: `Created record in "${collection.name}"`
			);
			onSaved();
			onClose();
		} catch (err) {
			errorMsg = err instanceof Error ? err.message : 'Failed to save record';
			toast.error(errorMsg);
		} finally {
			saving = false;
		}
	}
</script>

<Drawer {open} onClose={requestClose} maxWidth="max-w-xl">
	<!-- PocketBase Clean Header -->
	<div class="flex items-center justify-between px-6 pt-5 pb-3">
		<h2 class="text-base font-normal text-foreground">
			{editingRecord ? 'Edit ' : 'Create '}<strong class="font-semibold">{collection.name}</strong> record
		</h2>
		<div class="relative flex items-center gap-1.5">
			{#if editingRecord}
				<button
					type="button"
					onclick={() => (menuOpen = !menuOpen)}
					title="Record actions"
					class="cursor-pointer rounded-full bg-secondary/80 p-1.5 text-muted-foreground transition hover:bg-secondary hover:text-foreground"
				>
					<MoreHorizontal class="h-4 w-4" />
				</button>
				{#if menuOpen}
					<div
						class="absolute top-10 right-8 z-30 w-52 overflow-hidden rounded-lg border border-border bg-card py-1 text-xs shadow-lg"
					>
						<button
							type="button"
							onclick={async () => {
								menuOpen = false;
								await navigator.clipboard?.writeText(JSON.stringify(editingRecord, null, 2)).catch(() => {});
								toast.success('Copied record JSON');
							}}
							class="flex w-full cursor-pointer items-center gap-2.5 px-3.5 py-2 text-left text-foreground hover:bg-muted"
						>
							<Copy class="h-3.5 w-3.5 text-muted-foreground" />
							<span>Copy JSON</span>
						</button>
						{#if onDelete && editingRecord.id !== undefined}
							<div class="my-1 border-t border-border"></div>
							<button
								type="button"
								onclick={() => {
									menuOpen = false;
									if (typeof editingRecord?.id === 'string' || typeof editingRecord?.id === 'number') onDelete?.(editingRecord.id);
								}}
								class="flex w-full cursor-pointer items-center gap-2.5 px-3.5 py-2 text-left text-destructive hover:bg-destructive/10"
							>
								<Trash2 class="h-3.5 w-3.5" />
								<span>Delete</span>
							</button>
						{/if}
					</div>
				{/if}
			{/if}
			<button
				type="button"
				onclick={requestClose}
				class="cursor-pointer rounded-md p-1.5 text-muted-foreground transition hover:bg-muted hover:text-foreground"
			>
				<X class="h-4 w-4" />
			</button>
		</div>
	</div>

	<form bind:this={formEl} onsubmit={handleSubmit} novalidate class="flex min-h-0 flex-1 flex-col">
		<div class="flex-1 space-y-3.5 overflow-y-auto px-6 py-3">
			<!-- id field (PocketBase style filled box) -->
			<div class="rounded-[5px] bg-secondary/75 px-3.5 py-2.5 transition focus-within:bg-secondary focus-within:ring-2 focus-within:ring-foreground/15">
				<label for="rec-id" class="mb-1 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
					<KeyRound class="h-3.5 w-3.5" />
					<span>id</span>
				</label>
				<input
					id="rec-id"
					type="text"
					readonly={Boolean(editingRecord) || isAuth || collection.id_type !== 'text'}
					value={recordId}
					oninput={(e) => (recordId = e.currentTarget.value)}
					placeholder="Leave empty to autogenerate..."
					class="w-full bg-transparent font-mono text-sm text-foreground outline-none placeholder:font-sans placeholder:text-muted-foreground/70 disabled:opacity-60"
				/>
			</div>

			{#if isAuth}
				<!-- email box with inline Public: Off/On toggle (PocketBase style) -->
				<div
					data-field="email"
					class="rounded-[5px] border border-transparent bg-secondary/75 px-3.5 py-2.5 transition focus-within:bg-secondary focus-within:ring-2 focus-within:ring-foreground/15 {invalidFields.email ? 'mb-field-invalid' : ''} {shaking && invalidFields.email ? 'animate-shake' : ''}"
				>
					<div class="mb-1 flex items-center justify-between">
						<label for="u-email" class="flex items-center gap-1.5 text-xs font-medium {invalidFields.email ? 'text-destructive' : 'text-muted-foreground'}">
							<Mail class="h-3.5 w-3.5" />
							<span>email <span class="text-destructive">*</span></span>
						</label>
						{#if !isSuperuser}
							<button
								type="button"
								onclick={() => (emailVisibility = !emailVisibility)}
								class="cursor-pointer rounded px-2 py-0.5 text-xs font-medium transition {emailVisibility
									? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'
									: 'text-muted-foreground hover:bg-background/60 hover:text-foreground'}"
							>
								Public: {emailVisibility ? 'On' : 'Off'}
							</button>
						{/if}
					</div>
					<input
						id="u-email"
						type="email"
						required
						aria-invalid={Boolean(invalidFields.email)}
						value={email}
						oninput={(e) => {
							email = e.currentTarget.value;
							clearFieldError('email');
						}}
						placeholder="user@example.com"
						class="w-full bg-transparent text-sm text-foreground outline-none placeholder:text-muted-foreground/60"
					/>
					{#if invalidFields.email}
						<p class="mt-1 text-[11px] font-medium text-destructive">{invalidFields.email}</p>
					{/if}
				</div>

				{#if editingRecord}
					<div class="pt-1">
						<Switch
							checked={changePassword}
							label="change password"
							onChange={(next) => {
								changePassword = next;
								if (!next) {
									password = '';
									confirmPassword = '';
								}
							}}
						/>
					</div>
				{/if}

				{#if !editingRecord || changePassword}
				<!-- Unified Split Password + Confirm box (PocketBase style) -->
				<div transition:slide={{ duration: 160, easing: cubicOut }}>
					<div
						data-field={invalidFields.password ? 'password' : 'confirmPassword'}
						class="grid grid-cols-1 divide-y divide-border/60 rounded-[5px] border border-transparent bg-secondary/75 transition focus-within:bg-secondary focus-within:ring-2 focus-within:ring-foreground/15 sm:grid-cols-2 sm:divide-x sm:divide-y-0 {invalidFields.password || invalidFields.confirmPassword ? 'mb-field-invalid' : ''} {shaking && (invalidFields.password || invalidFields.confirmPassword) ? 'animate-shake' : ''}"
					>
						<div class="px-3.5 py-2.5">
							<label for="u-pass" class="mb-1 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
								<Lock class="h-3.5 w-3.5" />
								<span>
									{editingRecord ? 'New password' : 'Password'}
									{#if !editingRecord}<span class="text-destructive">*</span>{/if}
								</span>
							</label>
							<div class="flex items-center gap-1.5">
								<input
									id="u-pass"
									type={showPassword ? 'text' : 'password'}
									required={!editingRecord}
									minlength={password ? 8 : undefined}
									value={password}
									oninput={(e) => (password = e.currentTarget.value)}
									placeholder={editingRecord ? 'Leave blank to keep' : 'Min 8 characters'}
									class="min-w-0 flex-1 bg-transparent text-sm text-foreground outline-none placeholder:text-muted-foreground/60"
								/>
								<button
									type="button"
									onclick={() => (showPassword = !showPassword)}
									title={showPassword ? 'Hide password' : 'Show password'}
									class="cursor-pointer rounded p-1 text-muted-foreground transition hover:bg-background/60 hover:text-foreground"
								>
									{#if showPassword}
										<EyeOff class="h-4 w-4" />
									{:else}
										<Eye class="h-4 w-4" />
									{/if}
								</button>
							</div>
						</div>
						<div class="px-3.5 py-2.5">
							<label for="u-pass-confirm" class="mb-1 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
								<Lock class="h-3.5 w-3.5" />
								<span>
									Confirm
									{#if !editingRecord || password}<span class="text-destructive">*</span>{/if}
								</span>
							</label>
							<div class="flex items-center gap-1.5">
								<input
									id="u-pass-confirm"
									type={showPassword ? 'text' : 'password'}
									required={!editingRecord || Boolean(password)}
									minlength={password ? 8 : undefined}
									value={confirmPassword}
									oninput={(e) => (confirmPassword = e.currentTarget.value)}
									placeholder={editingRecord ? 'Leave blank to keep' : 'Retype password'}
									class="min-w-0 flex-1 bg-transparent text-sm text-foreground outline-none placeholder:text-muted-foreground/60"
								/>
								<button
									type="button"
									onclick={() => (showPassword = !showPassword)}
									title={showPassword ? 'Hide password' : 'Show password'}
									class="cursor-pointer rounded p-1 text-muted-foreground transition hover:bg-background/60 hover:text-foreground"
								>
									{#if showPassword}
										<EyeOff class="h-4 w-4" />
									{:else}
										<Eye class="h-4 w-4" />
									{/if}
								</button>
							</div>
						</div>
					</div>
					<div class="mt-1.5 flex items-center justify-between px-0.5">
						<button
							type="button"
							onclick={generateRandomPassword}
							class="cursor-pointer text-xs text-muted-foreground transition hover:text-foreground hover:underline"
						>
							Generate and set random password
						</button>

					</div>
				</div>

				<!-- Clean standalone verified toggle + divider (PocketBase style) -->
				{/if}

				{#if !isSuperuser}
					<div class="flex items-center gap-3 pt-1 pb-2">
						<Switch checked={verified} onChange={(v) => (verified = v)} />
						<span class="text-sm text-foreground">verified</span>
					</div>
					{#if customFields.length > 0}
						<hr class="border-border/70" />
					{/if}
				{/if}
			{/if}

			{#if !isSuperuser}
				{#each customFields as field (field.name)}
					<div
						data-field={field.name}
						class="rounded-[5px] border border-transparent transition {invalidFields[field.name] ? 'mb-field-invalid' : ''} {shaking && invalidFields[field.name] ? 'animate-shake' : ''}"
					>
					{#if field.type === 'boolean'}
						<div class="flex items-center gap-3 py-1">
							<Switch
								checked={Boolean(boolValues[field.name])}
								onChange={(v) => (boolValues[field.name] = v)}
							/>
							<div>
								<div class="text-sm text-foreground">
									{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}
								</div>
								{#if field.help_text}
									<div class="text-xs text-muted-foreground">{field.help_text}</div>
								{/if}
							</div>
						</div>
					{:else if field.type === 'file'}
						<!-- PocketBase File Dropzone Box -->
						<div class="overflow-hidden rounded-[5px] bg-secondary/75">
							<div class="flex items-center gap-1.5 border-b border-border/60 px-3.5 py-2 text-xs font-medium text-muted-foreground">
								<FileImage class="h-3.5 w-3.5" />
								<span>{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}</span>
							</div>
							{#if values[field.name]}
								<div class="flex items-center justify-between gap-2 border-b border-border/50 bg-card/70 px-3.5 py-2">
									<div class="flex min-w-0 items-center gap-2.5">
										{#if isImageUrl(values[field.name])}
											<img
												src={values[field.name]}
												alt={field.name}
												class="h-9 w-9 rounded border border-border object-cover"
											/>
										{/if}
										{#if typeof values[field.name] === 'string' && (/^\/api\/files\//.test(values[field.name]) || /^https?:\/\//i.test(values[field.name]))}
											<a
												href={values[field.name]}
												target="_blank"
												rel="noopener noreferrer"
												class="truncate font-mono text-xs text-foreground underline"
											>
												{values[field.name]}
											</a>
										{:else}
											<span class="truncate font-mono text-xs text-foreground">
												{values[field.name]}
											</span>
										{/if}
									</div>
									<button
										type="button"
										onclick={() => (values = { ...values, [field.name]: '' })}
										class="cursor-pointer rounded p-1 text-muted-foreground hover:bg-muted hover:text-destructive"
									>
										<X class="h-3.5 w-3.5" />
									</button>
								</div>
							{/if}
							<!-- svelte-ignore a11y_no_static_element_interactions -->
							<label
								ondragover={(e) => {
									e.preventDefault();
									dragOverField = field.name;
								}}
								ondragleave={() => (dragOverField = null)}
								ondrop={(e) => handleFileDrop(field.name, e)}
								class="flex w-full cursor-pointer items-center justify-center gap-2 px-3.5 py-3 text-xs font-medium text-foreground transition hover:bg-secondary {dragOverField ===
								field.name
									? 'bg-accent ring-2 ring-inset ring-foreground/30'
									: ''}"
							>
								<CloudUpload class="h-4 w-4 text-muted-foreground" />
								<span>{uploadingField === field.name ? 'Uploading...' : 'Upload or drop new file'}</span>
								<input
									type="file"
									class="hidden"
									accept={field.mime_types?.join(',') || undefined}
									onchange={(e) => handleFileUpload(field.name, e.currentTarget.files?.[0])}
								/>
							</label>
						</div>
					{:else if field.type === 'relation'}
						{@const maxSel = field.max_select && field.max_select > 0 ? field.max_select : 1}
						{@const selectedList = parseRelationIds(values[field.name], maxSel)}
						<!-- PocketBase Relation Picker Field -->
						<div class="overflow-hidden rounded-[5px] bg-secondary/75">
							<div class="flex items-center justify-between border-b border-border/60 px-3.5 py-2 text-xs font-medium text-muted-foreground">
								<span class="flex items-center gap-1.5">
									<Share2 class="h-3.5 w-3.5" />
									{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}
								</span>
								{#if field.collection_name}
									<span class="font-mono text-xs">&rarr; {field.collection_name}{maxSel > 1 ? ` (max ${maxSel})` : ''}</span>
								{/if}
							</div>
							{#if selectedList.length > 0}
								<div class="flex flex-wrap gap-1.5 border-b border-border/50 bg-card/70 px-3.5 py-2.5">
									{#each selectedList as sid (sid)}
										{@const matched = (relationOptions[field.name] ?? []).find((o) => o.id === sid)}
										<span
											class="inline-flex items-center gap-1.5 rounded-md bg-secondary px-2.5 py-1 text-sm text-foreground"
										>
											<button
												type="button"
												title="Hover to preview, click to pin & scroll"
												onmouseenter={(e) => {
													if (!hoveredRelationTooltip?.pinned) showRelTooltip(e, matched?.record, false);
												}}
												onmouseleave={() => {
													if (!hoveredRelationTooltip?.pinned) hoveredRelationTooltip = null;
												}}
												onclick={(e) => {
													e.stopPropagation();
													if (hoveredRelationTooltip?.pinned) hoveredRelationTooltip = null;
													else showRelTooltip(e, matched?.record, true);
												}}
												class="inline-flex cursor-pointer items-center text-muted-foreground transition hover:text-foreground"
											>
												<Eye class="h-4 w-4" />
											</button>
											<span class="rounded bg-background/85 px-2 py-0.5 font-mono text-sm">{sid}</span>
											<button
												type="button"
												onclick={() => {
													const next = selectedList.filter((x) => x !== sid);
													values = { ...values, [field.name]: formatRelationIds(next, maxSel) };
												}}
												class="cursor-pointer rounded p-0.5 text-muted-foreground hover:text-destructive"
											>
												<X class="h-3 w-3" />
											</button>
										</span>
									{/each}
								</div>
							{/if}
							<button
								type="button"
								onclick={() => (openRelationPicker = field.name)}
								class="flex w-full cursor-pointer items-center justify-center gap-2 px-3.5 py-2.5 text-xs font-medium text-foreground transition hover:bg-secondary"
							>
								<Search class="h-3.5 w-3.5 text-muted-foreground" />
								<span>Open picker</span>
							</button>
						</div>
						<RelationPickerModal
							open={openRelationPicker === field.name}
							collectionName={field.collection_name ?? field.name}
							options={relationOptions[field.name] ?? []}
							selectedIds={selectedList}
							maxSelect={maxSel}
							onClose={() => (openRelationPicker = null)}
							onConfirm={(nextIds) => {
								values = { ...values, [field.name]: formatRelationIds(nextIds, maxSel) };
							}}
						/>
					{:else if field.type === 'select'}
						<div class="rounded-[5px] bg-secondary/75 px-3.5 py-2.5">
							<div class="mb-1.5 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
								<List class="h-3.5 w-3.5" />
								<span>{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}</span>
							</div>
							<Select
								bind:value={() => values[field.name] ?? '', (v) => (values = { ...values, [field.name]: v })}
								options={[
									{ value: '', label: 'Select option...' },
									...(field.values ?? []).map((v) => ({ value: v, label: v }))
								]}
							/>
						</div>
					{:else if field.type === 'editor'}
						<div class="overflow-hidden rounded-[5px] bg-secondary/75 focus-within:ring-2 focus-within:ring-foreground/15">
							<div class="flex items-center justify-between border-b border-border/60 px-3.5 py-2">
								<span class="flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
									<PenLine class="h-3.5 w-3.5" />
									{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}
								</span>
								<div class="flex flex-wrap items-center gap-1">
									{#each [
										{ lbl: 'B', wrap: ['<strong>', '</strong>'] },
										{ lbl: 'I', wrap: ['<em>', '</em>'] },
										{ lbl: 'H2', wrap: ['<h2>', '</h2>'] },
										{ lbl: 'Code', wrap: ['<code>', '</code>'] },
										{ lbl: 'Link', wrap: ['<a href="https://">', '</a>'] }
									] as fmt (fmt.lbl)}
										<button
											type="button"
											onclick={() =>
												(values[field.name] = (values[field.name] ?? '') + fmt.wrap[0] + 'text' + fmt.wrap[1])}
											class="cursor-pointer rounded bg-card px-1.5 py-0.5 font-mono text-xs font-semibold hover:bg-accent"
										>
											{fmt.lbl}
										</button>
									{/each}
								</div>
							</div>
							<textarea
								id="f-{field.name}"
								rows="4"
								required={field.required}
								value={values[field.name] ?? ''}
								oninput={(e) => (values[field.name] = e.currentTarget.value)}
								placeholder="<p>Rich HTML or Markdown content...</p>"
								class="w-full bg-transparent px-3.5 py-2.5 text-sm outline-none"
							></textarea>
						</div>
					{:else if field.type === 'geopoint'}
						{@const gp = (() => {
							try {
								const o = JSON.parse(values[field.name] || '{}');
								return { lat: o.lat ?? 13.7563, lon: o.lon ?? 100.5018 };
							} catch {
								return { lat: 13.7563, lon: 100.5018 };
							}
						})()}
						<div class="space-y-2 rounded-[5px] bg-secondary/75 p-3.5">
							<div class="flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
								<MapPin class="h-3.5 w-3.5" />
								<span>{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}</span>
							</div>
							<div class="grid grid-cols-2 gap-2">
								<input
									type="number"
									step="any"
									value={gp.lat}
									placeholder="Latitude"
									oninput={(e) =>
										(values[field.name] = JSON.stringify({
											lat: parseFloat(e.currentTarget.value) || 0,
											lon: gp.lon
										}))}
									class="w-full rounded bg-card px-3 py-1.5 font-mono text-xs outline-none"
								/>
								<input
									type="number"
									step="any"
									value={gp.lon}
									placeholder="Longitude"
									oninput={(e) =>
										(values[field.name] = JSON.stringify({
											lat: gp.lat,
											lon: parseFloat(e.currentTarget.value) || 0
										}))}
									class="w-full rounded bg-card px-3 py-1.5 font-mono text-xs outline-none"
								/>
							</div>
							<iframe
								title="Map preview"
								class="h-36 w-full rounded border border-border"
								src="https://www.openstreetmap.org/export/embed.html?bbox={gp.lon - 0.02},{gp.lat - 0.015},{gp.lon + 0.02},{gp.lat + 0.015}&layer=mapnik&marker={gp.lat},{gp.lon}"
							></iframe>
						</div>
					{:else if field.type === 'json' || field.type === 'vector'}
						<div class="rounded-[5px] bg-secondary/75 px-3.5 py-2.5 transition focus-within:bg-secondary focus-within:ring-2 focus-within:ring-foreground/15">
							<label for="f-{field.name}" class="mb-1 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
								{#if field.type === 'vector'}
									<Sparkles class="h-3.5 w-3.5" />
								{:else}
									<Braces class="h-3.5 w-3.5" />
								{/if}
								<span>{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}</span>
							</label>
							<textarea
								id="f-{field.name}"
								rows="3"
								required={field.required}
								value={values[field.name] ?? ''}
								oninput={(e) => (values[field.name] = e.currentTarget.value)}
								placeholder={field.type === 'vector' ? '[0.12, -0.34, ...]' : '{"key": "value"}'}
								class="w-full bg-transparent font-mono text-xs text-foreground outline-none placeholder:text-muted-foreground/60"
							></textarea>
						</div>
					{:else}
						<!-- Standard PocketBase Soft-Gray Input Box (text, email, url, number, datetime) -->
						<div class="rounded-[5px] bg-secondary/75 px-3.5 py-2.5 transition focus-within:bg-secondary focus-within:ring-2 focus-within:ring-foreground/15">
							<label for="f-{field.name}" class="mb-1 flex items-center gap-1.5 text-xs font-medium text-muted-foreground">
								{#if field.type === 'email'}
									<Mail class="h-3.5 w-3.5" />
								{:else if field.type === 'url'}
									<Link2 class="h-3.5 w-3.5" />
								{:else if field.type === 'number' || field.type === 'integer' || field.type === 'float'}
									<Hash class="h-3.5 w-3.5" />
								{:else if field.type === 'datetime' || field.type === 'autodate'}
									<Calendar class="h-3.5 w-3.5" />
								{:else}
									<Type class="h-3.5 w-3.5" />
								{/if}
								<span>{field.name}{#if field.required}<span class="text-destructive"> *</span>{/if}</span>
							</label>
							{#if field.type === 'number' || field.type === 'integer' || field.type === 'float'}
								<input
									id="f-{field.name}"
									type="number"
									step={field.only_int || field.type === 'integer' ? '1' : 'any'}
									required={field.required}
									value={values[field.name] ?? ''}
									oninput={(e) => (values[field.name] = e.currentTarget.value)}
									class="w-full bg-transparent text-sm text-foreground outline-none"
								/>
							{:else if field.type === 'datetime'}
								<input
									id="f-{field.name}"
									type="datetime-local"
									required={field.required}
									value={values[field.name] ?? ''}
									oninput={(e) => (values[field.name] = e.currentTarget.value)}
									class="w-full bg-transparent text-sm text-foreground outline-none"
								/>
							{:else if field.type === 'autodate'}
								<input
									id="f-{field.name}"
									type="text"
									readonly
									disabled
									value={values[field.name] || ''}
									placeholder={field.on_create && field.on_update
										? 'Auto-set on create & update'
										: field.on_update
											? 'Auto-set on update'
											: 'Auto-set on create'}
									class="w-full cursor-not-allowed bg-transparent font-mono text-xs text-muted-foreground outline-none"
								/>
							{:else}
								<input
									id="f-{field.name}"
									type={field.type === 'email' ? 'email' : field.type === 'url' ? 'url' : 'text'}
									required={field.required && !field.autogenerate_pattern}
									value={values[field.name] ?? ''}
									oninput={(e) => (values[field.name] = e.currentTarget.value)}
									placeholder={field.autogenerate_pattern
										? 'Leave empty to autogenerate...'
										: field.help_text || ''}
									class="w-full bg-transparent text-sm text-foreground outline-none placeholder:text-muted-foreground/70"
								/>
							{/if}
						</div>
					{/if}
					{#if invalidFields[field.name]}
						<p class="px-2 pb-1.5 text-[11px] font-medium text-destructive">{invalidFields[field.name]}</p>
					{/if}
					</div>
				{/each}
			{/if}

			{#if errorMsg}
				<p class="rounded-md bg-destructive/15 px-3.5 py-2.5 text-xs text-destructive">{errorMsg}</p>
			{/if}
		</div>

		<!-- PocketBase Clean Footer -->
		<div class="flex items-center justify-between border-t border-border bg-card px-6 py-3.5">
			<div class="flex items-center gap-3">
				<button
					type="button"
					onclick={requestClose}
					class="cursor-pointer rounded-md px-4 py-2 text-xs font-medium text-muted-foreground transition hover:bg-muted hover:text-foreground"
				>
					Close
				</button>
				{#if hasUnsavedChanges}
					<span class="inline-flex items-center gap-1.5 text-xs font-medium text-amber-600 dark:text-amber-400">
						<span class="h-1.5 w-1.5 rounded-full bg-amber-500"></span>
						Unsaved changes
					</span>
				{/if}
			</div>
			<button
				type="submit"
				disabled={saving}
				class="cursor-pointer rounded-md bg-primary px-6 py-2 text-xs font-semibold text-primary-foreground transition hover:opacity-90 disabled:opacity-50"
			>
				{saving ? 'Saving...' : editingRecord ? 'Save changes' : 'Create'}
			</button>
		</div>
	</form>
</Drawer>

{#if hoveredRelationTooltip}
	<div
		style="left: {hoveredRelationTooltip.x}px; {hoveredRelationTooltip.top !== undefined ? `top: ${hoveredRelationTooltip.top}px;` : `bottom: ${hoveredRelationTooltip.bottom}px;`}"
		class="{hoveredRelationTooltip.pinned ? 'pointer-events-auto' : 'pointer-events-none'} fixed z-70 flex max-h-72 w-96 flex-col overflow-hidden rounded-lg border border-zinc-700 bg-zinc-900 text-zinc-100 shadow-2xl"
	>
		{#if hoveredRelationTooltip.pinned}
			<div class="flex shrink-0 items-center justify-between border-b border-zinc-800 px-3 py-1.5 text-[11px] text-zinc-400">
				<span>Related record preview</span>
				<button
					type="button"
					onclick={() => (hoveredRelationTooltip = null)}
					class="cursor-pointer rounded p-0.5 text-zinc-400 hover:bg-zinc-800 hover:text-zinc-100"
				>
					<X class="h-3.5 w-3.5" />
				</button>
			</div>
		{/if}
		<JsonHighlight json={hoveredRelationTooltip.json} class="min-h-0 flex-1 overflow-y-auto p-3" />
	</div>
{/if}
