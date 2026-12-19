// Global tactile UI feedback & required-field shake/red validation for Microbase Admin UI
export function initGlobalUiFeedback(notifyError?: (msg: string) => void): () => void {
	if (typeof window === 'undefined') return () => {};

	let batchTimer: ReturnType<typeof setTimeout> | null = null;
	let firstInvalid: HTMLElement | null = null;
	let invalidCount = 0;

	const triggerShake = (el: HTMLElement) => {
		const targetBox = el.closest<HTMLElement>('[data-field]') ?? el;
		targetBox.classList.add('mb-field-invalid');
		el.setAttribute('aria-invalid', 'true');
		targetBox.classList.remove('animate-shake');
		void targetBox.offsetWidth;
		targetBox.classList.add('animate-shake');
	};

	const onInvalid = (e: Event) => {
		const target = e.target;
		if (
			!(target instanceof HTMLInputElement) &&
			!(target instanceof HTMLTextAreaElement) &&
			!(target instanceof HTMLSelectElement)
		) {
			return;
		}
		e.preventDefault();
		triggerShake(target);
		invalidCount++;
		if (!firstInvalid) firstInvalid = target;

		if (batchTimer) clearTimeout(batchTimer);
		batchTimer = setTimeout(() => {
			const el = firstInvalid;
			const count = invalidCount;
			firstInvalid = null;
			invalidCount = 0;
			batchTimer = null;

			if (el) {
				el.scrollIntoView({ behavior: 'smooth', block: 'center' });
				el.focus({ preventScroll: true });
			}
			if (notifyError) {
				const msg =
					count > 1
						? `Please fill in all required fields (${count} fields)`
						: 'Please fill in all required fields';
				notifyError(msg);
			}
		}, 40);
	};

	const onFieldEdit = (e: Event) => {
		const target = e.target;
		if (
			target instanceof HTMLInputElement ||
			target instanceof HTMLTextAreaElement ||
			target instanceof HTMLSelectElement
		) {
			const targetBox = target.closest<HTMLElement>('[data-field]') ?? target;
			if (targetBox.classList.contains('mb-field-invalid') && target.checkValidity()) {
				targetBox.classList.remove('mb-field-invalid', 'animate-shake');
				target.removeAttribute('aria-invalid');
			}
		}
	};

	window.addEventListener('invalid', onInvalid, true);
	window.addEventListener('input', onFieldEdit, true);
	window.addEventListener('change', onFieldEdit, true);

	return () => {
		if (batchTimer) clearTimeout(batchTimer);
		window.removeEventListener('invalid', onInvalid, true);
		window.removeEventListener('input', onFieldEdit, true);
		window.removeEventListener('change', onFieldEdit, true);
	};
}
