<script lang="ts">
	import { onMount } from 'svelte';
	import {
		ArrowUpCircle,
		CheckCircle2,
		ExternalLink,
		FlaskConical,
		Loader2,
		RefreshCw,
		ShieldAlert
	} from '@lucide/svelte';
	import { apiRequest } from '#lib/api/client.ts';
	import { confirmAction } from '#lib/stores/confirm.svelte.ts';
	import { toast } from '#lib/stores/toast.svelte.ts';

	interface UpdateCheckResult {
		current_version: string;
		latest_version: string;
		update_available: boolean;
		asset_name: string;
		has_checksum: boolean;
		release_url: string;
		published_at?: string;
		release_notes?: string;
		os: string;
		arch: string;
		executable_path?: string;
		writable: boolean;
	}

	interface UpdateApplyResult {
		dry_run: boolean;
		updated: boolean;
		requires_restart: boolean;
		current_version: string;
		target_version: string;
		asset_name: string;
		sha256: string;
		binary_size: number;
		executable_path?: string;
		writable: boolean;
		restarting?: boolean;
		steps: string[];
	}

	let checking = $state(false);
	let runningDry = $state(false);
	let applying = $state(false);
	let restarting = $state(false);
	let targetTag = $state('');
	let checkInfo = $state<UpdateCheckResult | null>(null);
	let lastResult = $state<UpdateApplyResult | null>(null);
	let errorMsg = $state('');

	async function checkUpdate(force = false) {
		checking = true;
		errorMsg = '';
		try {
			const params = new URLSearchParams();
			if (targetTag.trim()) params.set('to', targetTag.trim());
			if (force) params.set('force', '1');
			const q = params.toString() ? `?${params.toString()}` : '';
			checkInfo = await apiRequest<UpdateCheckResult>(`/api/system/update/check${q}`);
		} catch (err) {
			errorMsg = err instanceof Error ? err.message : 'Failed to check for updates';
			toast.error(errorMsg);
		} finally {
			checking = false;
		}
	}

	async function runDryRun() {
		runningDry = true;
		errorMsg = '';
		lastResult = null;
		try {
			const res = await apiRequest<UpdateApplyResult>('/api/system/update/apply', {
				method: 'POST',
				body: JSON.stringify({ to: targetTag.trim(), dry_run: true })
			});
			lastResult = res;
			toast.success(`Dry-run verified ${res.target_version} (SHA-256 OK)`);
		} catch (err) {
			errorMsg = err instanceof Error ? err.message : 'Dry-run verification failed';
			toast.error(errorMsg);
		} finally {
			runningDry = false;
		}
	}

	async function waitForRestartAndReload(expectedVersion: string) {
		restarting = true;
		await new Promise((r) => setTimeout(r, 1200));
		for (let i = 0; i < 30; i++) {
			try {
				const res = await fetch('/health', { cache: 'no-store' });
				if (res.ok) {
					const json = await res.json();
					const ver = json?.data?.version || json?.version || '';
					if (!expectedVersion || ver === expectedVersion || i >= 4) {
						toast.success(`Microbase ${ver || expectedVersion} is back online!`);
						window.location.reload();
						return;
					}
				}
			} catch {
				// Server is mid-restart; keep polling
			}
			await new Promise((r) => setTimeout(r, 1000));
		}
		restarting = false;
		toast.error('Server is taking longer than expected to come back — refresh the page manually.');
	}

	async function applyUpdate() {
		const target = targetTag.trim() || checkInfo?.latest_version || 'latest';
		const ok = await confirmAction({
			title: `Update Microbase to ${target}?`,
			description:
				'Microbase will download the release archive, verify its SHA-256 checksum against checksums.txt, atomically replace the server binary, and restart under a terminal-aware supervisor.',
			confirmLabel: 'Update Now'
		});
		if (!ok) return;

		applying = true;
		errorMsg = '';
		lastResult = null;
		try {
			const res = await apiRequest<UpdateApplyResult>('/api/system/update/apply', {
				method: 'POST',
				body: JSON.stringify({ to: targetTag.trim(), dry_run: false })
			});
			lastResult = res;
			if (res.updated) {
				if (res.restarting) {
					toast.success(`Updated to ${res.target_version} — restarting server...`);
					void waitForRestartAndReload(res.target_version);
				} else {
					toast.success(`Updated binary to ${res.target_version} — restart Microbase to apply`);
				}
			} else {
				toast.success('Already up to date');
			}
		} catch (err) {
			errorMsg = err instanceof Error ? err.message : 'Update failed';
			toast.error(errorMsg);
		} finally {
			applying = false;
		}
	}

	onMount(() => {
		checkUpdate(false);
	});
</script>

<section class="rounded-xl border border-border bg-card p-6 shadow-xs">
	<div class="flex items-start justify-between gap-4">
		<div class="min-w-0 flex-1">
			<div class="flex min-h-[24px] flex-wrap items-center gap-2">
				<ArrowUpCircle class="h-4 w-4 shrink-0 text-muted-foreground" />
				<h2 class="text-base font-semibold text-foreground">System Update</h2>
				{#if restarting}
					<span class="inline-flex items-center gap-1.5 rounded-full bg-amber-500/15 px-2.5 py-0.5 text-xs font-medium text-amber-600 dark:text-amber-400">
						<Loader2 class="h-3 w-3 animate-spin" />
						Restarting server...
					</span>
				{:else if checking}
					<span class="inline-flex items-center gap-1.5 rounded-full bg-muted px-2.5 py-0.5 text-xs font-medium text-muted-foreground">
						<Loader2 class="h-3 w-3 animate-spin" />
						Checking...
					</span>
				{:else if checkInfo}
					{#if checkInfo.update_available}
						<span class="rounded-full bg-amber-500/15 px-2.5 py-0.5 text-xs font-medium text-amber-600 dark:text-amber-400">
							Update available: {checkInfo.latest_version}
						</span>
					{:else}
						<span class="rounded-full bg-emerald-500/15 px-2.5 py-0.5 text-xs font-medium text-emerald-600 dark:text-emerald-400">
							Up to date
						</span>
					{/if}
				{:else if errorMsg}
					<span class="rounded-full bg-destructive/15 px-2.5 py-0.5 text-xs font-medium text-destructive">
						Check failed
					</span>
				{/if}
			</div>
			<p class="mt-1 text-xs text-muted-foreground">
				Check GitHub Releases, run a fail-closed SHA-256 dry-run check, or atomically update the Microbase binary.
			</p>
		</div>

		<button
			type="button"
			onclick={() => checkUpdate(true)}
			disabled={checking || runningDry || applying}
			class="inline-flex min-w-[144px] shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-md border border-border bg-background px-3 py-1.5 text-xs font-medium text-foreground transition hover:bg-accent disabled:cursor-not-allowed disabled:opacity-50"
		>
			<RefreshCw class="h-3.5 w-3.5 shrink-0 {checking ? 'animate-spin' : ''}" />
			<span>Check for updates</span>
		</button>
	</div>

	<div class="mt-4 grid min-h-[66px] grid-cols-1 gap-3 rounded-lg border border-border bg-muted/30 p-3.5 text-xs sm:grid-cols-3">
		<div>
			<div class="text-muted-foreground">Current version</div>
			<div class="mt-1 flex h-5 items-center font-mono font-semibold text-foreground">
				{#if checkInfo}
					<span>{checkInfo.current_version}</span>
				{:else}
					<span class="h-4 w-20 animate-pulse rounded bg-muted"></span>
				{/if}
			</div>
		</div>
		<div>
			<div class="text-muted-foreground">Latest release</div>
			<div class="mt-1 flex h-5 items-center gap-1.5 font-mono font-semibold text-foreground">
				{#if checkInfo}
					<span>{checkInfo.latest_version}</span>
					{#if checkInfo.release_url}
						<a
							href={checkInfo.release_url}
							target="_blank"
							rel="noreferrer"
							class="text-muted-foreground transition hover:text-foreground"
							title="View GitHub Release"
						>
							<ExternalLink class="h-3.5 w-3.5" />
						</a>
					{/if}
				{:else}
					<span class="h-4 w-24 animate-pulse rounded bg-muted"></span>
				{/if}
			</div>
		</div>
		<div>
			<div class="text-muted-foreground">Platform / Binary</div>
			<div class="mt-1 flex h-5 items-center font-mono text-foreground">
				{#if checkInfo}
					<span>{checkInfo.os}/{checkInfo.arch}</span>
					<span class="ml-1 text-[11px] {checkInfo.writable ? 'text-emerald-600 dark:text-emerald-400' : 'text-amber-600 dark:text-amber-400'}">
						({checkInfo.writable ? 'writable' : 'read-only'})
					</span>
				{:else}
					<span class="h-4 w-28 animate-pulse rounded bg-muted"></span>
				{/if}
			</div>
		</div>
	</div>

	{#if checkInfo && !checkInfo.writable}
		<div class="mt-3 flex items-start gap-2 rounded-lg border border-amber-500/30 bg-amber-500/10 p-3 text-xs text-amber-700 dark:text-amber-300">
			<ShieldAlert class="mt-0.5 h-4 w-4 shrink-0" />
			<span>
				Executable path <code class="font-mono">{checkInfo.executable_path || '(unknown)'}</code> is not writable by the running process. You can still run <strong>Dry-Run Verify</strong>, or update via Docker image / <code class="font-mono">sudo microbase update</code>.
			</span>
		</div>
	{/if}

	<div class="mt-4 flex flex-wrap items-end gap-2.5">
		<div class="min-w-[180px] flex-1">
			<label for="update-target-tag" class="block text-xs font-medium text-muted-foreground">
				Target tag (optional, leave empty for latest)
			</label>
			<input
				id="update-target-tag"
				type="text"
				bind:value={targetTag}
				placeholder={checkInfo?.latest_version || 'v0.12.20'}
				class="mt-1 w-full rounded-md border border-input bg-background px-3 py-1.5 font-mono text-xs text-foreground placeholder:text-muted-foreground focus:border-ring focus:outline-none"
			/>
		</div>

		<button
			type="button"
			onclick={runDryRun}
			disabled={checking || runningDry || applying}
			class="inline-flex min-w-[148px] shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-md border border-border bg-secondary px-3.5 py-1.5 text-xs font-medium text-secondary-foreground transition hover:bg-secondary/80 disabled:cursor-not-allowed disabled:opacity-50"
		>
			<FlaskConical class="h-3.5 w-3.5 shrink-0" />
			<span>{runningDry ? 'Verifying...' : 'Dry-Run Verify'}</span>
		</button>

		<button
			type="button"
			onclick={applyUpdate}
			disabled={checking || runningDry || applying || restarting || (checkInfo !== null && !checkInfo.writable) || (checkInfo !== null && !checkInfo.update_available && !targetTag.trim())}
			class="inline-flex min-w-[122px] shrink-0 cursor-pointer items-center justify-center gap-1.5 rounded-md bg-foreground px-3.5 py-1.5 text-xs font-semibold text-background transition hover:opacity-90 disabled:cursor-not-allowed disabled:opacity-50"
		>
			<ArrowUpCircle class="h-3.5 w-3.5 shrink-0" />
			<span>{restarting ? 'Restarting...' : applying ? 'Updating...' : 'Update Now'}</span>
		</button>
	</div>

	{#if errorMsg}
		<div class="mt-3 rounded-lg border border-destructive/40 bg-destructive/10 p-3 text-xs text-destructive">
			{errorMsg}
		</div>
	{/if}

	{#if lastResult}
		<div class="mt-4 rounded-lg border border-border bg-muted/40 p-3.5 text-xs">
			<div class="flex items-center justify-between gap-2 font-medium text-foreground">
				<span class="inline-flex items-center gap-1.5">
					<CheckCircle2 class="h-4 w-4 text-emerald-600 dark:text-emerald-400" />
					{lastResult.dry_run
						? `Dry-Run Passed (${lastResult.target_version}) — Binary untouched`
						: lastResult.updated
							? `Updated to ${lastResult.target_version} — Restart Microbase to apply`
							: 'Already up to date'}
				</span>
				{#if lastResult.sha256}
					<span class="font-mono text-[11px] text-muted-foreground">
						SHA-256: {lastResult.sha256.slice(0, 16)}…
					</span>
				{/if}
			</div>
			{#if lastResult.steps?.length}
				<ul class="mt-2 space-y-1 font-mono text-[11px] text-muted-foreground">
					{#each lastResult.steps as step (step)}
						<li>✓ {step}</li>
					{/each}
				</ul>
			{/if}
		</div>
	{/if}
</section>
