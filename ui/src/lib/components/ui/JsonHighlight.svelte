<script lang="ts">
	interface Props {
		json: string;
		class?: string;
	}

	type TokenKind = 'key' | 'string' | 'number' | 'boolean' | 'null' | 'punct' | 'plain';

	interface Token {
		kind: TokenKind;
		text: string;
	}

	let { json, class: className = '' }: Props = $props();

	const tokenRegex =
		/("(?:\\u[a-fA-F0-9]{4}|\\[^u]|[^\\"])*"(?:\s*:)?|\b(?:true|false)\b|\bnull\b|-?\d+(?:\.\d*)?(?:[eE][+-]?\d+)?|[{}\[\],:])/g;

	function tokenize(input: string): Token[] {
		const out: Token[] = [];
		let lastIndex = 0;
		for (const m of input.matchAll(tokenRegex)) {
			const idx = m.index ?? 0;
			if (idx > lastIndex) {
				out.push({ kind: 'plain', text: input.slice(lastIndex, idx) });
			}
			const raw = m[0];
			if (raw.startsWith('"')) {
				if (raw.endsWith(':')) {
					const colonIdx = raw.lastIndexOf(':');
					out.push({ kind: 'key', text: raw.slice(0, colonIdx) });
					out.push({ kind: 'punct', text: raw.slice(colonIdx) });
				} else {
					out.push({ kind: 'string', text: raw });
				}
			} else if (raw === 'true' || raw === 'false') {
				out.push({ kind: 'boolean', text: raw });
			} else if (raw === 'null') {
				out.push({ kind: 'null', text: raw });
			} else if (/^[{}\[\],:]$/.test(raw)) {
				out.push({ kind: 'punct', text: raw });
			} else {
				out.push({ kind: 'number', text: raw });
			}
			lastIndex = idx + raw.length;
		}
		if (lastIndex < input.length) {
			out.push({ kind: 'plain', text: input.slice(lastIndex) });
		}
		return out;
	}

	const kindClass: Record<TokenKind, string> = {
		key: 'text-sky-300',
		string: 'text-emerald-300',
		number: 'text-amber-300',
		boolean: 'text-violet-300',
		null: 'text-rose-400 italic',
		punct: 'text-zinc-500',
		plain: 'text-zinc-200'
	};

	const tokens = $derived(tokenize(json));
</script>

<pre class="font-mono text-xs leading-relaxed whitespace-pre-wrap break-words {className}">{#each tokens as tok, i (i)}<span class={kindClass[tok.kind]}>{tok.text}</span>{/each}</pre>
