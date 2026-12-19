<script lang="ts">
	import { AlertCircle, AlertTriangle, CheckCircle2, Info, X } from '@lucide/svelte';
	import { cubicOut } from 'svelte/easing';
	import { fly } from 'svelte/transition';
	import { toast } from '#lib/stores/toast.svelte.ts';
</script>

{#if toast.items.length > 0}
	<div class="pointer-events-none fixed top-5 left-1/2 z-[70] flex w-full max-w-md -translate-x-1/2 flex-col gap-2 px-4">
		{#each toast.items as item (item.id)}
			<!-- svelte-ignore a11y_no_static_element_interactions -->
			<div
				onmouseenter={() => toast.pause(item.id)}
				onmouseleave={() => toast.resume(item.id)}
				transition:fly={{ y: -24, duration: 240, easing: cubicOut }}
				class="pointer-events-auto relative overflow-hidden rounded-lg border px-4 py-3 text-xs shadow-xl backdrop-blur-md {item.type ===
				'error'
					? 'border-destructive/45 bg-card/95 text-destructive'
					: item.type === 'warning'
						? 'border-amber-500/45 bg-card/95 text-foreground'
						: item.type === 'info'
							? 'border-blue-500/45 bg-card/95 text-foreground'
							: 'border-emerald-500/45 bg-card/95 text-foreground'}"
			>
				<div class="flex items-start gap-2.5">
					{#if item.type === 'error'}
						<AlertCircle class="animate-pop mt-0.5 h-4 w-4 shrink-0 text-destructive" />
					{:else if item.type === 'warning'}
						<AlertTriangle class="animate-pop mt-0.5 h-4 w-4 shrink-0 text-amber-500" />
					{:else if item.type === 'info'}
						<Info class="animate-pop mt-0.5 h-4 w-4 shrink-0 text-blue-500" />
					{:else}
						<CheckCircle2 class="animate-pop mt-0.5 h-4 w-4 shrink-0 text-emerald-500" />
					{/if}
					<span class="min-w-0 flex-1 select-text break-words leading-relaxed">{item.message}</span>
					<button
						type="button"
						onclick={() => toast.dismiss(item.id)}
						class="cursor-pointer rounded p-0.5 opacity-70 transition hover:bg-muted hover:opacity-100"
					>
						<X class="h-3.5 w-3.5" />
					</button>
				</div>
				<div
					class="absolute right-0 bottom-0 left-0 h-0.5 origin-left {item.type === 'error'
						? 'bg-destructive/60'
						: item.type === 'warning'
							? 'bg-amber-500/60'
							: item.type === 'info'
								? 'bg-blue-500/60'
								: 'bg-emerald-500/60'}"
					style="animation: mbToastBar {item.durationMs}ms linear forwards; animation-play-state: {item.paused ? 'paused' : 'running'};"
				></div>
			</div>
		{/each}
	</div>
{/if}
