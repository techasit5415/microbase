<script lang="ts">
	import { onMount, type Snippet } from 'svelte';
	import { Database, Eye, EyeOff, KeyRound, Lock, LogIn, User } from '@lucide/svelte';
	import { ADMIN_TOKEN_KEY, AUTH_EXPIRED_EVENT, apiRequest } from '#lib/api/client.ts';
	import { appSettings } from '#lib/stores/appSettings.svelte.ts';
	import { toast } from '#lib/stores/toast.svelte.ts';

	interface Props {
		children: Snippet;
	}

	let { children }: Props = $props();

	let checking = $state(true);
	let hasSuperuser = $state(true);
	let authenticated = $state(false);
	let dbMissing = $state(false);
	let dbMessage = $state('');

	let email = $state('');
	let password = $state('');
	let confirmPassword = $state('');
	let otp = $state('');
	let showPassword = $state(false);
	let submitting = $state(false);
	let errorMsg = $state('');
	let invalidFields = $state<Record<string, string>>({});
	let shakeTick = $state(0);

	function clearInvalid(field: string) {
		if (invalidFields[field]) {
			const next = { ...invalidFields };
			delete next[field];
			invalidFields = next;
		}
	}

	function triggerValidationShake(errors: Record<string, string>) {
		invalidFields = errors;
		shakeTick++;
		const firstMsg = Object.values(errors)[0] || 'Please fill in all required fields';
		errorMsg = firstMsg;
		toast.error(firstMsg);
	}

		async function checkStatus() {
		checking = true;
		dbMissing = false;
		dbMessage = '';
		try {
			const status = await apiRequest<{ has_superuser: boolean; database_connected?: boolean; message?: string }>('/api/superusers/status');
			if (status.database_connected === false) {
				dbMissing = true;
				dbMessage = status.message || 'PostgreSQL is not connected. Set DATABASE_URL in microbase.conf or pass --db and restart Microbase.';
				authenticated = false;
				toast.error('PostgreSQL is not connected — please configure DATABASE_URL');
				return;
			}
			hasSuperuser = status.has_superuser;
			// Clean up any legacy localStorage token from older versions.
			localStorage.removeItem(ADMIN_TOKEN_KEY);
			if (hasSuperuser) {
				const verify = await fetch('/api/superusers/me', {
					credentials: 'same-origin'
				});
				if (verify.ok) {
					const me = await verify.json().catch(() => null);
					authenticated = me?.role === 'superuser' || me?.data?.role === 'superuser';
				} else {
					authenticated = false;
				}
			} else {
				authenticated = false;
			}
		} catch (err) {
			dbMissing = true;
			dbMessage = err instanceof Error ? err.message : 'Unable to reach Microbase server or PostgreSQL.';
			authenticated = false;
			toast.error('Database / Server connection failed');
		} finally {
			checking = false;
		}
	}

	onMount(() => {
		const handleAuthExpired = () => {
			authenticated = false;
			errorMsg = 'Session expired. Please sign in again.';
		};
		window.addEventListener(AUTH_EXPIRED_EVENT, handleAuthExpired);

		checkStatus();

		return () => {
			window.removeEventListener(AUTH_EXPIRED_EVENT, handleAuthExpired);
		};
	});

	async function handleSubmit(e: SubmitEvent) {
		e.preventDefault();
		errorMsg = '';
		const form = e.currentTarget as HTMLFormElement | null;
		if (form) {
			const fd = new FormData(form);
			const fEmail = String(fd.get('email') ?? '');
			const fPass = String(fd.get('password') ?? '');
			if (fEmail) email = fEmail;
			if (fPass) password = fPass;
		}

		const nextErrors: Record<string, string> = {};
		if (!email.trim() || !email.trim().includes('@')) {
			nextErrors.email = 'Please enter a valid email address';
		}
		if (!password || password.length < 8) {
			nextErrors.password = 'Password must be at least 8 characters';
		}
		if (!hasSuperuser) {
			if (!confirmPassword || password !== confirmPassword) {
				nextErrors.confirmPassword = 'Passwords do not match';
			}
			if (otp.trim().length !== 8) {
				nextErrors.otp = 'Enter the 8-digit setup OTP from the server log';
			}
		}
		if (Object.keys(nextErrors).length > 0) {
			triggerValidationShake(nextErrors);
			return;
		}
		invalidFields = {};

		submitting = true;
		try {
			const endpoint = hasSuperuser ? '/api/superusers/login' : '/api/superusers/setup';
			const payload = hasSuperuser
				? { email: email.trim(), password }
				: { email: email.trim(), password, otp: otp.trim() };

			await apiRequest<{ token: string }>(endpoint, {
				method: 'POST',
				body: JSON.stringify(payload)
			});
			const wasSetup = !hasSuperuser;
			hasSuperuser = true;
			authenticated = true;
			appSettings.load();
			toast.success(wasSetup ? 'Superuser account created' : 'Signed in as Superuser');
		} catch (err) {
			errorMsg = err instanceof Error ? err.message : 'Authentication failed';
		} finally {
			submitting = false;
		}
	}
</script>

{#if checking}
	<div class="flex h-screen w-screen items-center justify-center bg-background text-sm text-muted-foreground">
		Loading Microbase...
	</div>
{:else if dbMissing}
	<div class="flex min-h-screen items-center justify-center bg-background p-4">
		<div class="w-full max-w-lg rounded-xl border border-amber-500/40 bg-card p-6 shadow-xl">
			<div class="flex items-center gap-3">
				<div class="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg bg-amber-500/15 text-amber-600 dark:text-amber-400">
					<Database class="h-5 w-5" />
				</div>
				<div>
					<h1 class="text-base font-semibold text-foreground">PostgreSQL Not Connected</h1>
					<p class="text-xs text-muted-foreground">Microbase requires a PostgreSQL database to run.</p>
				</div>
			</div>

			<p class="mt-4 rounded-md bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-800 dark:text-amber-300">
				{dbMessage}
			</p>

			<div class="mt-4 space-y-2 text-xs text-muted-foreground">
				<p class="font-medium text-foreground">Quick setup:</p>
				<p>1. Edit <code class="rounded bg-muted px-1 py-0.5 font-mono text-foreground">microbase.conf</code> (or run <code class="rounded bg-muted px-1 py-0.5 font-mono text-foreground">microbase init-config</code>):</p>
				<pre class="overflow-x-auto rounded-md bg-muted p-3 font-mono text-[11px] text-foreground">DATABASE_URL=postgres://microbase:microbase@localhost:5432/microbase?sslmode=disable
JWT_SECRET=replace-with-a-random-32-char-secret</pre>
				<p>2. Or pass it directly via CLI flag and restart:</p>
				<pre class="overflow-x-auto rounded-md bg-muted p-3 font-mono text-[11px] text-foreground">./microbase serve --db "postgres://microbase:microbase@localhost:5432/microbase?sslmode=disable"</pre>
			</div>

			<div class="mt-5 flex items-center justify-end gap-2">
				<button
					type="button"
					onclick={checkStatus}
					class="cursor-pointer rounded-md bg-foreground px-4 py-2 text-xs font-semibold text-background transition hover:opacity-90"
				>
					Retry connection
				</button>
			</div>
		</div>
	</div>
{:else if !authenticated}
	<div class="flex min-h-screen w-screen items-center justify-center bg-muted/25 p-6">
		<div class="grid w-full max-w-5xl grid-cols-1 items-center gap-12 lg:grid-cols-2 lg:gap-16">
			<!-- Left Column: Brand Showcase -->
			<div class="flex flex-col items-start px-2">
				<div class="mb-5 flex h-12 w-12 items-center justify-center rounded-lg bg-foreground text-background shadow-sm">
					<Database class="h-6 w-6" />
				</div>
				<span class="text-xs font-semibold tracking-wide text-muted-foreground">
					PostgreSQL &middot; pgvector &middot; Redis
				</span>
				<h1 class="mt-1.5 text-3xl font-bold tracking-tight text-foreground">
					Microbase
				</h1>
				<p class="mt-3 max-w-sm text-sm leading-relaxed text-muted-foreground">
					Manage collections, auth providers, outbound webhooks, and vector search from one lightweight binary.
				</p>
			</div>

			<!-- Right Column: Clean Elevated Login / Setup Card -->
			<div class="w-full max-w-md justify-self-center rounded-lg border border-border bg-card p-8 shadow-sm lg:justify-self-end">
				<div class="mb-6">
					<h2 class="text-xl font-bold tracking-tight text-foreground">
						{hasSuperuser ? 'Sign in' : 'First-time setup'}
					</h2>
					<p class="mt-1 text-xs text-muted-foreground">
						{hasSuperuser
							? 'Sign in with your Superuser account to open the dashboard.'
							: 'Create your first Superuser account using the 8-digit OTP from the server log.'}
					</p>
				</div>

				<form onsubmit={handleSubmit} novalidate class="space-y-4">
					{#key `${shakeTick}-${Boolean(invalidFields.email)}`}
						<div class={invalidFields.email ? 'animate-shake' : ''}>
							<label for="su-email" class="mb-1.5 block text-xs font-medium {invalidFields.email ? 'text-destructive' : 'text-foreground'}">
								Email <span class="text-destructive">*</span>
							</label>
							<div class="relative">
								<User class="pointer-events-none absolute top-1/2 left-3.5 h-4 w-4 -translate-y-1/2 {invalidFields.email ? 'text-destructive' : 'text-muted-foreground'}" />
								<input
									id="su-email"
									name="email"
									autocomplete="username"
									type="email"
									required
									aria-invalid={Boolean(invalidFields.email)}
									value={email}
									oninput={(e) => {
										email = e.currentTarget.value;
										clearInvalid('email');
									}}
									placeholder="admin@microbase.dev"
									class="w-full rounded-md border border-input bg-muted/30 py-2.5 pr-3.5 pl-10 text-sm outline-none transition focus:border-ring focus:bg-background {invalidFields.email ? 'mb-field-invalid' : ''}"
								/>
							</div>
							{#if invalidFields.email}
								<p class="mt-1 text-[11px] font-medium text-destructive">{invalidFields.email}</p>
							{/if}
						</div>
					{/key}

					{#key `${shakeTick}-${Boolean(invalidFields.password)}`}
						<div class={invalidFields.password ? 'animate-shake' : ''}>
							<label for="su-pass" class="mb-1.5 block text-xs font-medium {invalidFields.password ? 'text-destructive' : 'text-foreground'}">
								Password <span class="text-destructive">*</span>
							</label>
							<div class="relative">
								<Lock class="pointer-events-none absolute top-1/2 left-3.5 h-4 w-4 -translate-y-1/2 {invalidFields.password ? 'text-destructive' : 'text-muted-foreground'}" />
								<input
									id="su-pass"
									name="password"
									autocomplete={hasSuperuser ? 'current-password' : 'new-password'}
									type={showPassword ? 'text' : 'password'}
									required
									minlength="8"
									aria-invalid={Boolean(invalidFields.password)}
									value={password}
									oninput={(e) => {
										password = e.currentTarget.value;
										clearInvalid('password');
									}}
									placeholder="••••••••"
									class="w-full rounded-md border border-input bg-muted/30 py-2.5 pr-10 pl-10 text-sm outline-none transition focus:border-ring focus:bg-background {invalidFields.password ? 'mb-field-invalid' : ''}"
								/>
								<button
									type="button"
									onclick={() => (showPassword = !showPassword)}
									title={showPassword ? 'Hide password' : 'Show password'}
									class="absolute top-1/2 right-2.5 -translate-y-1/2 cursor-pointer rounded p-1 text-muted-foreground hover:text-foreground"
								>
									{#if showPassword}
										<EyeOff class="h-4 w-4" />
									{:else}
										<Eye class="h-4 w-4" />
									{/if}
								</button>
							</div>
							{#if invalidFields.password}
								<p class="mt-1 text-[11px] font-medium text-destructive">{invalidFields.password}</p>
							{/if}
						</div>
					{/key}

					{#if !hasSuperuser}
						{#key `${shakeTick}-${Boolean(invalidFields.confirmPassword)}`}
							<div class={invalidFields.confirmPassword ? 'animate-shake' : ''}>
								<label for="su-confirm" class="mb-1.5 block text-xs font-medium {invalidFields.confirmPassword ? 'text-destructive' : 'text-foreground'}">
									Confirm password <span class="text-destructive">*</span>
								</label>
								<div class="relative">
									<Lock class="pointer-events-none absolute top-1/2 left-3.5 h-4 w-4 -translate-y-1/2 {invalidFields.confirmPassword ? 'text-destructive' : 'text-muted-foreground'}" />
									<input
										id="su-confirm"
										type="password"
										required
										minlength="8"
										aria-invalid={Boolean(invalidFields.confirmPassword)}
										value={confirmPassword}
										oninput={(e) => {
											confirmPassword = e.currentTarget.value;
											clearInvalid('confirmPassword');
										}}
										placeholder="••••••••"
										class="w-full rounded-md border border-input bg-muted/30 py-2.5 pr-3.5 pl-10 text-sm outline-none transition focus:border-ring focus:bg-background {invalidFields.confirmPassword ? 'mb-field-invalid' : ''}"
									/>
								</div>
								{#if invalidFields.confirmPassword}
									<p class="mt-1 text-[11px] font-medium text-destructive">{invalidFields.confirmPassword}</p>
								{/if}
							</div>
						{/key}

						{#key `${shakeTick}-${Boolean(invalidFields.otp)}`}
							<div class={invalidFields.otp ? 'animate-shake' : ''}>
								<label for="su-otp" class="mb-1.5 block text-xs font-medium {invalidFields.otp ? 'text-destructive' : 'text-foreground'}">
									8-Digit Setup OTP <span class="text-destructive">*</span> <span class="text-muted-foreground">(valid 5m)</span>
								</label>
								<div class="relative">
									<KeyRound class="pointer-events-none absolute top-1/2 left-3.5 h-4 w-4 -translate-y-1/2 {invalidFields.otp ? 'text-destructive' : 'text-muted-foreground'}" />
									<input
										id="su-otp"
										type="text"
										inputmode="numeric"
										required
										minlength="8"
										maxlength="8"
										aria-invalid={Boolean(invalidFields.otp)}
										value={otp}
										oninput={(e) => {
											otp = e.currentTarget.value.replace(/\D/g, '').slice(0, 8);
											clearInvalid('otp');
										}}
										placeholder="12345678"
										class="w-full rounded-md border border-input bg-muted/30 py-2.5 pr-3.5 pl-10 font-mono text-sm tracking-[0.25em] outline-none transition focus:border-ring focus:bg-background {invalidFields.otp ? 'mb-field-invalid' : ''}"
									/>
								</div>
								{#if invalidFields.otp}
									<p class="mt-1 text-[11px] font-medium text-destructive">{invalidFields.otp}</p>
								{/if}
							</div>
						{/key}
					{/if}

					{#if errorMsg}
						<p class="rounded-md bg-destructive/15 px-3 py-2 text-xs text-destructive">{errorMsg}</p>
					{/if}

					<button
						type="submit"
						disabled={submitting}
						class="mt-2 flex w-full cursor-pointer items-center justify-center gap-2 rounded-md bg-foreground py-2.5 text-sm font-medium text-background shadow-xs transition hover:opacity-90 disabled:opacity-50"
					>
						<LogIn class="h-4 w-4" />
						{submitting ? 'Please wait...' : hasSuperuser ? 'Sign in' : 'Create & Sign in'}
					</button>
				</form>
			</div>
		</div>
	</div>
{:else}
	{@render children()}
{/if}
