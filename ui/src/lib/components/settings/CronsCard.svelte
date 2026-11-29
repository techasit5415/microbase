<script lang="ts">
	import { onMount } from 'svelte';
	import { cubicOut } from 'svelte/easing';
	import { slide } from 'svelte/transition';
	import { Clock, Database, Globe, KeyRound, Mail, Play, Plus, RefreshCw, Trash2, X } from '@lucide/svelte';
	import { apiRequest } from '#lib/api/client.ts';
	import Select from '#lib/components/ui/Select.svelte';
	import Switch from '#lib/components/ui/Switch.svelte';
	import { confirmAction } from '#lib/stores/confirm.svelte.ts';
	import { toast } from '#lib/stores/toast.svelte.ts';

	interface CronJob {
		id: string;
		expression: string;
		kind: 'system' | 'http' | 'sql' | 'email';
		target?: string;
		method?: string;
		payload?: string;
		headers?: Record<string, string>;
		has_token?: boolean;
		description: string;
		enabled: boolean;
		is_system?: boolean;
		max_backups?: number;
		last_run_at?: string;
		last_status?: string;
	}

	interface CronRunLog {
		id: number;
		cron_id: string;
		status: string;
		duration_ms: number;
		success: boolean;
		created_at: string;
	}

	let crons = $state<CronJob[]>([]);
	let runningId = $state<string | null>(null);
	let showCreate = $state(false);
	let creating = $state(false);
	let editingId = $state<string | null>(null);
	let editExpr = $state('');
	let editMaxBackups = $state(7);
	let savingEdit = $state(false);
	let expandedLogsId = $state<string | null>(null);
	let cronLogs = $state<CronRunLog[]>([]);
	let loadingLogs = $state(false);

	// New cron form state
	let newId = $state('');
	let newExpr = $state('*/5 * * * *');
	let newKind = $state<'http' | 'sql' | 'email'>('http');
	let newMethod = $state('POST');
	let newTarget = $state('');
	let newPayload = $state('');
	let newAuthToken = $state('');
	let newHeadersJson = $state('');
	let newEmailSubject = $state('');
	let newEmailBody = $state('');
	let newDesc = $state('');

	const kindOptions = [
		{ value: 'http', label: 'HTTP Request / Webhook' },
		{ value: 'sql', label: 'SQL Query (PostgreSQL)' },
		{ value: 'email', label: 'Email (SMTP)' }
	];

	function matchCronField(field: string, val: number, minVal: number, maxVal: number): boolean | null {
		let matched = false;
		for (const rawPart of field.split(',')) {
			let part = rawPart.trim();
			if (!part) return null;
			let step = 1;
			const hasStep = part.includes('/');
			if (hasStep) {
				const sp = part.split('/');
				if (sp.length !== 2) return null;
				const n = Number(sp[1]);
				if (!Number.isInteger(n) || n <= 0) return null;
				step = n;
				part = sp[0];
			}
			if (part === '*') {
				if ((val - minVal) % step === 0) matched = true;
				continue;
			}
			if (part.includes('-')) {
				const rp = part.split('-');
				if (rp.length !== 2) return null;
				const lo = Number(rp[0]);
				const hi = Number(rp[1]);
				if (!Number.isInteger(lo) || !Number.isInteger(hi) || lo < minVal || hi > maxVal || lo > hi) return null;
				if (val >= lo && val <= hi && (val - lo) % step === 0) matched = true;
				continue;
			}
			const num = Number(part);
			if (!Number.isInteger(num) || num < minVal || num > maxVal) return null;
			if (val === num || (hasStep && val >= num && (val - num) % step === 0)) matched = true;
		}
		return matched;
	}

	function describeAndNextRun(expr: string): { valid: boolean; text: string } {
		const parts = expr.trim().split(/\s+/);
		if (parts.length !== 5) return { valid: false, text: 'Must have 5 fields (minute hour day month weekday)' };
		const [minF, hourF, domF, monF, dowF] = parts;
		const limits: [number, number][] = [
			[0, 59],
			[0, 23],
			[1, 31],
			[1, 12],
			[0, 7]
		];
		for (let i = 0; i < 5; i++) {
			if (matchCronField(parts[i], limits[i][0], limits[i][0], limits[i][1]) === null) {
				return { valid: false, text: `Invalid cron field #${i + 1} (${parts[i]})` };
			}
		}
		const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat', 'Sun'];
		const pad2 = (s: string) => s.padStart(2, '0');
		let summary = '';
		if (minF === '*' && hourF === '*' && domF === '*' && monF === '*' && dowF === '*') {
			summary = 'Every minute';
		} else if (minF.startsWith('*/') && hourF === '*' && domF === '*' && monF === '*' && dowF === '*') {
			summary = `Every ${minF.slice(2)} minutes`;
		} else if (/^\d+$/.test(minF) && hourF.startsWith('*/') && domF === '*' && monF === '*' && dowF === '*') {
			summary = `Every ${hourF.slice(2)} hours at :${pad2(minF)}`;
		} else if (/^\d+$/.test(minF) && hourF === '*' && domF === '*' && monF === '*' && dowF === '*') {
			summary = `Every hour at :${pad2(minF)}`;
		} else if (/^\d+$/.test(minF) && /^\d+$/.test(hourF) && domF === '*' && monF === '*' && dowF === '*') {
			summary = `Daily at ${pad2(hourF)}:${pad2(minF)}`;
		} else if (/^\d+$/.test(minF) && /^\d+$/.test(hourF) && domF === '*' && monF === '*' && /^\d$/.test(dowF)) {
			summary = `Weekly on ${days[Number(dowF)] ?? dowF} at ${pad2(hourF)}:${pad2(minF)}`;
		} else {
			summary = `Schedule ${expr.trim()}`;
		}

		const now = new Date();
		const probe = new Date(now.getTime());
		probe.setSeconds(0, 0);
		probe.setMinutes(probe.getMinutes() + 1);
		let nextStr = '';
		for (let step = 0; step < 60 * 24 * 31; step++) {
			const mOk = matchCronField(minF, probe.getMinutes(), 0, 59);
			const hOk = matchCronField(hourF, probe.getHours(), 0, 23);
			const dOk = matchCronField(domF, probe.getDate(), 1, 31);
			const moOk = matchCronField(monF, probe.getMonth() + 1, 1, 12);
			const wd = probe.getDay();
			const wOk = matchCronField(dowF, wd, 0, 7) || (wd === 0 && matchCronField(dowF, 7, 0, 7));
			if (mOk && hOk && dOk && moOk && wOk) {
				const hhmm = `${String(probe.getHours()).padStart(2, '0')}:${String(probe.getMinutes()).padStart(2, '0')}`;
				const isToday = probe.toDateString() === now.toDateString();
				const tomorrow = new Date(now);
				tomorrow.setDate(now.getDate() + 1);
				const isTomorrow = probe.toDateString() === tomorrow.toDateString();
				nextStr = isToday
					? hhmm
					: isTomorrow
						? `Tomorrow ${hhmm}`
						: `${days[probe.getDay()]} ${probe.getDate()}/${probe.getMonth() + 1} ${hhmm}`;
				break;
			}
			probe.setMinutes(probe.getMinutes() + 1);
		}
		return { valid: true, text: nextStr ? `${summary} · next: ${nextStr}` : summary };
	}

	let exprPreview = $derived(describeAndNextRun(newExpr));
	let editExprPreview = $derived(describeAndNextRun(editExpr));

	const methodOptions = [
		{ value: 'POST', label: 'POST' },
		{ value: 'GET', label: 'GET' },
		{ value: 'PUT', label: 'PUT' },
		{ value: 'DELETE', label: 'DELETE' }
	];

	const presets = [
		{ label: 'Every 5 min', expr: '*/5 * * * *' },
		{ label: 'Hourly', expr: '0 * * * *' },
		{ label: 'Daily 08:00', expr: '0 8 * * *' },
		{ label: 'Daily 00:00', expr: '0 0 * * *' },
		{ label: 'Weekly Mon', expr: '0 9 * * 1' }
	];

	async function load() {
		try {
			const res = await apiRequest<{ items: CronJob[] }>('/api/crons');
			crons = res.items ?? [];
		} catch {
			// ignore
		}
	}

	onMount(load);

	async function createCron(e: SubmitEvent) {
		e.preventDefault();
		if (!newId.trim() || !newExpr.trim() || !newTarget.trim()) return;
		if (!exprPreview.valid) {
			toast.error(exprPreview.text);
			return;
		}
		let headers: Record<string, string> = {};
		if (newKind === 'http' && newHeadersJson.trim()) {
			try {
				headers = JSON.parse(newHeadersJson);
			} catch {
				toast.error('Custom headers must be valid JSON (e.g. {"X-API-Key": "secret"})');
				return;
			}
		}
		let payload = '';
		if (newKind === 'http') {
			payload = newPayload.trim();
		} else if (newKind === 'email') {
			payload = JSON.stringify({
				subject: newEmailSubject.trim() || `Microbase Report: ${newId.trim()}`,
				body: newEmailBody
			});
		}
		creating = true;
		try {
			await apiRequest('/api/crons', {
				method: 'POST',
				body: JSON.stringify({
					id: newId.trim(),
					expression: newExpr.trim(),
					kind: newKind,
					method: newKind === 'http' ? newMethod : '',
					target: newTarget.trim(),
					payload,
					headers: newKind === 'http' ? headers : {},
					auth_token: newKind === 'http' ? newAuthToken.trim() : '',
					description:
						newDesc.trim() ||
						(newKind === 'http'
							? `${newMethod} ${newTarget.trim()}`
							: newKind === 'email'
								? `Email to ${newTarget.trim()}`
								: 'Scheduled SQL query'),
					enabled: true
				})
			});
			toast.success(`Created cron job "${newId.trim()}"`);
			newId = '';
			newTarget = '';
			newPayload = '';
			newAuthToken = '';
			newHeadersJson = '';
			newEmailSubject = '';
			newEmailBody = '';
			newDesc = '';
			showCreate = false;
			await load();
		} catch (err) {
			toast.error(err, 'Failed to create cron job');
		} finally {
			creating = false;
		}
	}

	async function toggleEnabled(job: CronJob, next: boolean) {
		try {
			await apiRequest(`/api/crons/${encodeURIComponent(job.id)}`, {
				method: 'PATCH',
				body: JSON.stringify({ enabled: next })
			});
			job.enabled = next;
			toast.success(`${job.id} ${next ? 'enabled' : 'paused'}`);
		} catch (err) {
			toast.error(err);
		}
	}

	async function runNow(id: string) {
		runningId = id;
		try {
			const res = await apiRequest<{ result?: string }>(`/api/crons/${encodeURIComponent(id)}/run`, {
				method: 'POST'
			});
			toast.success(`Executed "${id}"${res?.result ? `: ${res.result}` : ''}`);
			await load();
		} catch (err) {
			toast.error(err, `Failed to execute "${id}"`);
			await load();
		} finally {
			runningId = null;
		}
	}

	async function removeCron(id: string) {
		const ok = await confirmAction({
			title: `Delete cron "${id}"?`,
			description: 'This scheduled job will be permanently removed.',
			confirmLabel: 'Delete',
			destructive: true
		});
		if (!ok) return;
		try {
			await apiRequest(`/api/crons/${encodeURIComponent(id)}`, { method: 'DELETE' });
			toast.success(`Deleted cron "${id}"`);
			await load();
		} catch (err) {
			toast.error(err);
		}
	}

	function startEdit(job: CronJob) {
		if (editingId === job.id) {
			editingId = null;
			return;
		}
		editingId = job.id;
		editExpr = job.expression;
		editMaxBackups = job.max_backups ?? 7;
	}

	async function saveEdit(job: CronJob) {
		savingEdit = true;
		try {
			const payload: Record<string, unknown> = { expression: editExpr.trim() };
			if (job.id === '__mbAutoBackup__') {
				payload.max_backups = Number(editMaxBackups) || 0;
			}
			await apiRequest(`/api/crons/${encodeURIComponent(job.id)}`, {
				method: 'PATCH',
				body: JSON.stringify(payload)
			});
			toast.success(`Updated "${job.id}"`);
			editingId = null;
			await load();
		} catch (err) {
			toast.error(err, 'Failed to update cron job');
		} finally {
			savingEdit = false;
		}
	}

	async function loadLogs(id: string) {
		loadingLogs = true;
		try {
			const res = await apiRequest<{ items: CronRunLog[] }>(`/api/crons/${encodeURIComponent(id)}/logs`);
			cronLogs = res.items ?? [];
		} catch {
			cronLogs = [];
		} finally {
			loadingLogs = false;
		}
	}

	async function toggleLogs(id: string) {
		if (expandedLogsId === id) {
			expandedLogsId = null;
			return;
		}
		expandedLogsId = id;
		await loadLogs(id);
	}

	function fmtTime(iso?: string): string {
		if (!iso) return '';
		const m = iso.match(/^(\d{4}-\d{2}-\d{2})T(\d{2}:\d{2}:\d{2})/);
		return m ? `${m[1]} ${m[2]}` : iso;
	}
</script>

<div class="rounded-md border border-border bg-card p-5">
	<div class="mb-4 flex items-center justify-between gap-3">
		<div>
			<div class="flex items-center gap-2">
				<Clock class="h-4 w-4 text-muted-foreground" />
				<h2 class="text-sm font-semibold">Cron Jobs</h2>
			</div>
			<p class="mt-0.5 text-xs text-muted-foreground">
				Built-in maintenance tasks and custom scheduled HTTP Webhooks or PostgreSQL SQL queries.
			</p>
		</div>
		<button
			type="button"
			onclick={() => (showCreate = !showCreate)}
			class="inline-flex shrink-0 cursor-pointer items-center gap-1.5 rounded-md bg-foreground px-3.5 py-2 text-xs font-semibold text-background transition hover:opacity-90"
		>
			{#if showCreate}
				<X class="h-3.5 w-3.5" /> Close
			{:else}
				<Plus class="h-3.5 w-3.5" /> New cron job
			{/if}
		</button>
	</div>

	{#if showCreate}
		<form
			onsubmit={createCron}
			transition:slide={{ duration: 180, easing: cubicOut }}
			class="mb-5 space-y-3.5 rounded-md border border-border bg-muted/30 p-4"
		>
			<div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
				<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
					<label for="cron-id" class="mb-0.5 block text-xs font-medium text-muted-foreground">Job ID *</label>
					<input
						id="cron-id"
						type="text"
						required
						bind:value={newId}
						placeholder="e.g. cleanup_expired_tokens"
						class="w-full bg-transparent font-mono text-xs outline-none"
					/>
				</div>
				<div>
					<div class="mb-1 text-xs font-medium text-muted-foreground">Action Type</div>
					<Select bind:value={newKind} options={kindOptions} class="w-full" />
				</div>
			</div>

			<div>
				<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
					<label for="cron-expr" class="mb-0.5 block text-xs font-medium text-muted-foreground">
						Cron expression * (minute hour day month weekday)
					</label>
					<input
						id="cron-expr"
						type="text"
						required
						bind:value={newExpr}
						placeholder="*/5 * * * *"
						class="w-full bg-transparent font-mono text-xs outline-none"
					/>
				</div>
				<div class="mt-1.5 flex flex-wrap items-center justify-between gap-2">
					<span class="font-mono text-[11px] {exprPreview.valid ? 'text-emerald-600 dark:text-emerald-400' : 'text-destructive'}">
						{exprPreview.text}
					</span>
					<div class="flex flex-wrap gap-1.5">
						{#each presets as p (p.expr)}
							<button
								type="button"
								onclick={() => (newExpr = p.expr)}
								class="cursor-pointer rounded border border-border bg-card px-2 py-0.5 text-[11px] text-muted-foreground transition hover:bg-accent hover:text-foreground"
							>
								{p.label} <code class="ml-0.5 font-mono">{p.expr}</code>
							</button>
						{/each}
					</div>
				</div>
			</div>

			{#if newKind === 'http'}
				<div class="grid grid-cols-1 gap-3 sm:grid-cols-4">
					<div>
						<div class="mb-1 text-xs font-medium text-muted-foreground">Method</div>
						<Select bind:value={newMethod} options={methodOptions} class="w-full" />
					</div>
					<div class="rounded-[5px] bg-secondary/75 px-3 py-2 sm:col-span-3">
						<label for="cron-url" class="mb-0.5 block text-xs font-medium text-muted-foreground">Target URL *</label>
						<input
							id="cron-url"
							type="url"
							required
							bind:value={newTarget}
							placeholder="https://discord.com/api/webhooks/... or https://api.example.com/hook"
							class="w-full bg-transparent font-mono text-xs outline-none"
						/>
					</div>
				</div>
				<div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
					<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
						<label for="cron-token" class="mb-0.5 block text-xs font-medium text-muted-foreground">Bearer Token (optional, encrypted)</label>
						<input
							id="cron-token"
							type="password"
							bind:value={newAuthToken}
							placeholder="Authorization: Bearer ..."
							class="w-full bg-transparent font-mono text-xs outline-none"
						/>
					</div>
					<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
						<label for="cron-headers" class="mb-0.5 block text-xs font-medium text-muted-foreground">Custom Headers JSON (optional)</label>
						<input
							id="cron-headers"
							type="text"
							bind:value={newHeadersJson}
							placeholder={'{"X-API-Key": "secret"}'}
							class="w-full bg-transparent font-mono text-xs outline-none"
						/>
					</div>
				</div>
				{#if newMethod !== 'GET'}
					<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
						<label for="cron-body" class="mb-0.5 block text-xs font-medium text-muted-foreground">JSON Payload (optional)</label>
						<textarea
							id="cron-body"
							rows="2"
							bind:value={newPayload}
							placeholder={'{"content": "Daily report ping from Microbase!"}'}
							class="w-full bg-transparent font-mono text-xs outline-none"
						></textarea>
					</div>
				{/if}
			{:else if newKind === 'email'}
				<div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
					<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
						<label for="cron-email-to" class="mb-0.5 block text-xs font-medium text-muted-foreground">Recipient Email(s) * (comma-separated)</label>
						<input
							id="cron-email-to"
							type="text"
							required
							bind:value={newTarget}
							placeholder="admin@example.com, ops@example.com"
							class="w-full bg-transparent font-mono text-xs outline-none"
						/>
					</div>
					<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
						<label for="cron-email-subj" class="mb-0.5 block text-xs font-medium text-muted-foreground">Email Subject *</label>
						<input
							id="cron-email-subj"
							type="text"
							required
							bind:value={newEmailSubject}
							placeholder="Daily Microbase Report"
							class="w-full bg-transparent text-xs outline-none"
						/>
					</div>
				</div>
				<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
					<label for="cron-email-body" class="mb-0.5 block text-xs font-medium text-muted-foreground">Email Body * (uses Mail Settings SMTP)</label>
					<textarea
						id="cron-email-body"
						rows="3"
						required
						bind:value={newEmailBody}
						placeholder="Hello team, here is your scheduled notification from Microbase..."
						class="w-full bg-transparent text-xs outline-none"
					></textarea>
				</div>
			{:else}
				<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
					<label for="cron-sql" class="mb-0.5 block text-xs font-medium text-muted-foreground">PostgreSQL Query *</label>
					<textarea
						id="cron-sql"
						rows="3"
						required
						bind:value={newTarget}
						placeholder="DELETE FROM _logs WHERE created_at < NOW() - INTERVAL '14 days';"
						class="w-full bg-transparent font-mono text-xs outline-none"
					></textarea>
				</div>
			{/if}

			<div class="rounded-[5px] bg-secondary/75 px-3 py-2">
				<label for="cron-desc" class="mb-0.5 block text-xs font-medium text-muted-foreground">Description (optional)</label>
				<input
					id="cron-desc"
					type="text"
					bind:value={newDesc}
					placeholder="Short description of what this cron job does..."
					class="w-full bg-transparent text-xs outline-none"
				/>
			</div>

			<div class="flex justify-end gap-2">
				<button
					type="button"
					onclick={() => (showCreate = false)}
					class="cursor-pointer rounded-md px-3.5 py-1.5 text-xs font-medium text-muted-foreground hover:bg-muted"
				>
					Cancel
				</button>
				<button
					type="submit"
					disabled={creating}
					class="cursor-pointer rounded-md bg-foreground px-4 py-1.5 text-xs font-semibold text-background transition hover:opacity-90 disabled:opacity-50"
				>
					{creating ? 'Creating...' : 'Create cron job'}
				</button>
			</div>
		</form>
	{/if}

	<div class="divide-y divide-border rounded-md border border-border">
		{#each crons as job (job.id)}
			{@const sched = describeAndNextRun(job.expression)}
			<div class="px-4 py-3">
				<div class="flex flex-wrap items-center justify-between gap-3">
					<div class="min-w-0 flex-1 space-y-1">
						<div class="flex flex-wrap items-center gap-2">
							<span class="font-mono text-xs font-semibold text-foreground">{job.id}</span>
							<code class="rounded bg-muted px-2 py-0.5 font-mono text-[11px] text-muted-foreground">{job.expression}</code>
							{#if job.is_system}
								<span class="rounded bg-muted px-1.5 py-0.5 text-[10px] font-semibold text-muted-foreground uppercase">System</span>
							{:else if job.kind === 'sql'}
								<span class="inline-flex items-center gap-1 rounded bg-sky-500/15 px-1.5 py-0.5 text-[10px] font-semibold text-sky-700 dark:text-sky-400">
									<Database class="h-3 w-3" /> SQL
								</span>
							{:else if job.kind === 'email'}
								<span class="inline-flex items-center gap-1 rounded bg-emerald-500/15 px-1.5 py-0.5 text-[10px] font-semibold text-emerald-700 dark:text-emerald-400">
									<Mail class="h-3 w-3" /> Email
								</span>
							{:else}
								<span class="inline-flex items-center gap-1 rounded bg-purple-500/15 px-1.5 py-0.5 text-[10px] font-semibold text-purple-700 dark:text-purple-400">
									<Globe class="h-3 w-3" /> {job.method || 'HTTP'}
								</span>
							{/if}
							{#if job.has_token}
								<span class="inline-flex items-center gap-0.5 rounded bg-amber-500/15 px-1.5 py-0.5 text-[10px] font-medium text-amber-700 dark:text-amber-300">
									<KeyRound class="h-3 w-3" /> Auth
								</span>
							{/if}
							{#if job.headers && Object.keys(job.headers).length > 0}
								<span class="rounded bg-muted px-1.5 py-0.5 font-mono text-[10px] text-muted-foreground">
									+{Object.keys(job.headers).length} hdr
								</span>
							{/if}
							{#if job.id === '__mbAutoBackup__'}
								<span class="rounded bg-amber-500/15 px-1.5 py-0.5 font-mono text-[10px] text-amber-700 dark:text-amber-300">
									{job.max_backups && job.max_backups > 0 ? `Keep ${job.max_backups} files` : 'Keep all'}
								</span>
							{/if}
						</div>
						<p class="truncate text-xs text-muted-foreground">{job.description || job.target}</p>
						{#if sched.valid}
							<p class="font-mono text-[11px] text-muted-foreground/85">{sched.text}</p>
						{/if}
						{#if job.last_run_at || job.last_status}
							<div class="flex flex-wrap items-center gap-2 text-[11px]">
								{#if job.last_run_at}
									<span class="font-mono text-muted-foreground">Last run: {fmtTime(job.last_run_at)}</span>
								{/if}
								{#if job.last_status}
									<span
										class="rounded px-1.5 py-0.5 font-mono {job.last_status.startsWith('error')
											? 'bg-destructive/15 text-destructive'
											: 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'}"
									>
										{job.last_status}
									</span>
								{/if}
							</div>
						{/if}
					</div>

					<div class="flex items-center gap-2">
						<Switch checked={job.enabled} onChange={(v) => toggleEnabled(job, v)} />
						<button
							type="button"
							onclick={() => startEdit(job)}
							class="cursor-pointer rounded-md border border-border bg-background px-2.5 py-1.5 text-xs font-medium text-foreground transition hover:bg-muted"
						>
							{editingId === job.id ? 'Close' : 'Edit'}
						</button>
						<button
							type="button"
							onclick={() => toggleLogs(job.id)}
							class="cursor-pointer rounded-md border border-border bg-background px-2.5 py-1.5 text-xs font-medium text-foreground transition hover:bg-muted"
						>
							History
						</button>
						<button
							type="button"
							disabled={runningId === job.id}
							onclick={async () => {
								await runNow(job.id);
								if (expandedLogsId === job.id) await loadLogs(job.id);
							}}
							class="inline-flex cursor-pointer items-center gap-1.5 rounded-md border border-border bg-background px-3 py-1.5 text-xs font-medium text-foreground transition hover:bg-muted disabled:opacity-50"
						>
							{#if runningId === job.id}
								<RefreshCw class="h-3.5 w-3.5 animate-spin" /> Running...
							{:else}
								<Play class="h-3.5 w-3.5" /> Run
							{/if}
						</button>
						{#if !job.is_system}
							<button
								type="button"
								onclick={() => removeCron(job.id)}
								title="Delete cron job"
								class="cursor-pointer rounded-md p-1.5 text-muted-foreground transition hover:bg-destructive/15 hover:text-destructive"
							>
								<Trash2 class="h-3.5 w-3.5" />
							</button>
						{/if}
					</div>
				</div>

				{#if editingId === job.id}
					<div class="mt-3 flex flex-wrap items-end gap-3 rounded-md border border-border bg-muted/30 p-3 text-xs">
						<div class="min-w-[180px] flex-1">
							<label for="edit-expr-{job.id}" class="mb-1 block text-[11px] font-medium text-muted-foreground">Schedule (5-field cron)</label>
							<input
								id="edit-expr-{job.id}"
								type="text"
								bind:value={editExpr}
								class="w-full rounded border border-input bg-background px-2.5 py-1.5 font-mono text-xs outline-none focus:border-ring"
							/>
							<p class="mt-1 font-mono text-[11px] {editExprPreview.valid ? 'text-emerald-600 dark:text-emerald-400' : 'text-destructive'}">
								{editExprPreview.text}
							</p>
						</div>
						{#if job.id === '__mbAutoBackup__'}
							<div class="w-40">
								<label for="edit-keep-{job.id}" class="mb-1 block text-[11px] font-medium text-muted-foreground">Keep latest files (0 = all)</label>
								<input
									id="edit-keep-{job.id}"
									type="number"
									min="0"
									max="365"
									bind:value={editMaxBackups}
									class="w-full rounded border border-input bg-background px-2.5 py-1.5 font-mono text-xs outline-none focus:border-ring"
								/>
							</div>
						{/if}
						<button
							type="button"
							disabled={savingEdit}
							onclick={() => saveEdit(job)}
							class="cursor-pointer rounded-md bg-primary px-3.5 py-1.5 text-xs font-semibold text-primary-foreground transition hover:opacity-90 disabled:opacity-50"
						>
							{savingEdit ? 'Saving...' : 'Save'}
						</button>
					</div>
				{/if}

				{#if expandedLogsId === job.id}
					<div class="mt-3 rounded-md border border-border bg-muted/30 p-3">
						<div class="mb-2 flex items-center justify-between">
							<span class="text-[11px] font-semibold text-foreground">Run History (latest 50)</span>
							<button
								type="button"
								onclick={() => loadLogs(job.id)}
								class="cursor-pointer text-[11px] text-muted-foreground hover:text-foreground"
							>
								Refresh
							</button>
						</div>
						{#if loadingLogs}
							<p class="text-[11px] text-muted-foreground">Loading history...</p>
						{:else if cronLogs.length === 0}
							<p class="text-[11px] text-muted-foreground">No runs recorded yet.</p>
						{:else}
							<div class="max-h-56 divide-y divide-border overflow-y-auto">
								{#each cronLogs as log (log.id)}
									<div class="flex flex-wrap items-center justify-between gap-2 py-1.5 text-[11px]">
										<div class="flex flex-wrap items-center gap-2">
											<span
												class="rounded px-1.5 py-0.5 font-mono {log.success
													? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-400'
													: 'bg-destructive/15 text-destructive'}"
											>
												{log.status}
											</span>
											<span class="font-mono text-muted-foreground">{log.duration_ms}ms</span>
										</div>
										<span class="font-mono text-muted-foreground">{fmtTime(log.created_at)}</span>
									</div>
								{/each}
							</div>
						{/if}
					</div>
				{/if}
			</div>
		{/each}
	</div>
</div>
