// @ts-check
// Every page has a URL that the server renders. In an open page, a link, the
// result of an action and new mail all lead to the same step: ask for a URL, and
// let Datastar change what differs. The server says in data attributes of #app
// which page it is.

const app = () => document.getElementById('app');

// The server formats dates and needs to know where the user is.
document.cookie = `holub-zone=${Intl.DateTimeFormat().resolvedOptions().timeZone}; path=/; max-age=31536000; samesite=lax`;

/* ── Selecting everything ── */

/** @returns {HTMLInputElement | null} */
const all = () => document.querySelector('#select-all');
/** @returns {HTMLInputElement[]} */
const picks = () => [...document.querySelectorAll('.r-list-row input[type=checkbox]')].filter((el) => el instanceof HTMLInputElement);
let wholeOf = ''; // the page and its newest message when everything was ticked

const whole = () => `${location.pathname.split('/')[2]} ${all()?.value}`;

document.addEventListener('change', (e) => {
	const box = all();
	if (!box) return;
	if (e.target === box) {
		for (const pick of picks()) pick.checked = box.checked;
		wholeOf = whole();
	} else if (e.target instanceof Element && e.target.closest('.r-list-row')) {
		box.checked = false;
	}
});

/** After new mail or an action, everything is no longer what the user ticked. */
function keepAll() {
	const box = all();
	if (!box?.checked) return;
	if (whole() === wholeOf) for (const pick of picks()) pick.checked = true;
	else box.checked = false;
}

/* ── Dragging conversations and folders onto mailboxes ── */

/** @type {{ rows?: HTMLElement[], path?: string } | undefined} */
let dragged;

/** @param {EventTarget | null} target */
function dropOn(target) {
	const to = target instanceof Element ? target.closest('.folders [data-path]') : null;
	if (!(to instanceof HTMLElement) || !dragged) return null;
	if (dragged.rows) {
		const list = document.getElementById('threads');
		return to.dataset.mail !== undefined && (list?.dataset.search !== undefined || to.dataset.mailbox !== list?.dataset.mailbox) ? to : null;
	}
	const path = dragged.path ?? '', into = to.dataset.path ?? '';
	const around = path.slice(0, Math.max(path.lastIndexOf('/'), 0));
	return to.dataset.holds !== undefined && into !== around && !`${into}/`.startsWith(`${path}/`) ? to : null;
}

/** @param {Element | null} to */
function mark(to) {
	for (const el of document.querySelectorAll('.drop')) if (el !== to) el.classList.remove('drop');
	to?.classList.add('drop');
}

document.addEventListener('dragstart', (e) => {
	if (!(e.target instanceof Element) || !e.dataTransfer) return;
	const row = e.target.closest('#threads .r-list-row');
	const link = e.target.closest('.folders [data-folder]');
	const list = document.getElementById('threads');
	let text = '';
	if (row instanceof HTMLElement && list) {
		const ticked = picks().filter((pick) => pick.checked).map((pick) => /** @type {HTMLElement} */ (pick.closest('.r-list-row')));
		const rows = ticked.includes(row) ? ticked : [row];
		dragged = { rows };
		const count = all()?.checked && all()?.name && ticked.includes(row) ? list.dataset.total : rows.length;
		text = rows.length > 1 ? `${list.dataset.many}${count}` : row.querySelector('.r-list-subtitle')?.textContent ?? '';
	} else if (link instanceof HTMLElement && !document.getElementById('compose')) { // moving a folder shows a new page
		dragged = { path: link.dataset.path };
		text = link.querySelector('span')?.textContent ?? '';
		// Changing the page at once would end the drag in Chrome.
		setTimeout(() => document.body.classList.toggle('drags-folder', !!dragged));
	} else {
		return;
	}
	const note = document.createElement('div');
	note.className = 'drag-note';
	note.textContent = text;
	document.body.append(note);
	e.dataTransfer.setDragImage(note, -12, -4);
	setTimeout(() => note.remove());
	// Without the address of the link: dropped elsewhere, it would open there.
	e.dataTransfer.clearData();
	e.dataTransfer.setData('application/x-holub', '1');
	e.dataTransfer.effectAllowed = 'move';
});

document.addEventListener('dragover', (e) => {
	if (!dragged) return;
	const to = dropOn(e.target);
	mark(to);
	if (to) e.preventDefault();
});

document.addEventListener('drop', (e) => {
	const to = dropOn(e.target);
	if (!to || !dragged) return;
	e.preventDefault();
	const { rows, path } = dragged;
	const form = document.getElementById(rows ? 'threads' : 'move-folder');
	if (!(form instanceof HTMLFormElement)) return;
	if (rows) {
		for (const pick of picks()) pick.checked = rows.some((row) => row.contains(pick));
		const box = all();
		if (box?.checked && !picks().every((pick) => pick.checked)) box.checked = false;
		const field = document.createElement('input');
		field.type = 'hidden';
		field.name = 'to';
		field.value = to.dataset.mailbox ?? '';
		form.append(field);
		form.requestSubmit();
		setTimeout(() => field.remove());
	} else {
		/** @type {Record<string, string>} */
		const values = { path: path ?? '', in: to.dataset.path ?? '', back: location.pathname };
		for (const [name, value] of Object.entries(values)) /** @type {HTMLInputElement} */ (form.elements.namedItem(name)).value = value;
		form.requestSubmit();
	}
});

document.addEventListener('dragend', () => {
	dragged = undefined;
	mark(null);
	document.body.classList.remove('drags-folder');
	refresh();
});

/* ── Pages ── */

let loading = false;
let state = 0; // the newest that the server told of
let logged = 0; // lines in the log, for administrators

/** @param {string} url */
function go(url) {
	const { pathname, search } = new URL(url, location.href);
	document.querySelector('.r-sidebar:popover-open')?.hidePopover();
	app()?.dispatchEvent(new CustomEvent('go', { detail: pathname + search }));
}

/** Follows what the server says about the page that was just shown. */
function arrived() {
	const root = app();
	if (!root) return;
	const url = root.dataset.pageUrl ?? '';
	if (url !== location.pathname + location.search) {
		history.pushState(null, '', url);
		if (!root.querySelector('[data-focus]')) root.querySelector('main')?.focus({ preventScroll: true });
	}
	keepAll();
	document.title = root.dataset.title ?? '';
	if (root.dataset.flash) {
		document.dispatchEvent(new CustomEvent('ruta:toast', { detail: { tone: root.dataset.tone, message: root.dataset.flash } }));
		delete root.dataset.flash;
	}
}

/** Shows new mail, unless the page is busy or holds what the user typed. */
function refresh() {
	const root = app();
	if (!root || loading || dragged || root.dataset.still !== undefined || document.querySelector('dialog[open]')) return;
	const newLog = root.dataset.log !== undefined && logged > Number(root.dataset.log);
	if (state <= Number(root.dataset.state) && !newLog) return;
	// A field that is being filled in would lose its text.
	const field = document.activeElement;
	if (field?.closest('main') && field.matches('input:not([type=checkbox]), textarea, select')) return;
	go(root.dataset.pageUrl ?? location.href);
}

document.addEventListener('datastar-fetch', (e) => {
	const { type, el } = /** @type {CustomEvent} */ (e).detail;
	if (type === 'started') loading = true;
	if (type === 'finished') {
		loading = false;
		if (el?.id === 'compose') saved();
		// What was typed is done with, unless the server refused it.
		else if (el instanceof HTMLFormElement && app()?.dataset.tone !== 'danger') el.reset();
		arrived();
		refresh();
	}
	// The session ended, or the page is gone: a whole new page explains it.
	if (type === 'error') {
		if (el?.id === 'compose') failed();
		else if (el === app()) location.assign(pending ?? location.href);
		else location.reload();
	}
});

/** @type {string | undefined} where the last link led */
let pending;

document.addEventListener('click', (e) => {
	if (e.defaultPrevented || e.button || e.ctrlKey || e.metaKey || e.shiftKey || e.altKey || !(e.target instanceof Element)) return;
	const link = e.target.closest('a');
	if (!link || link.target || link.hasAttribute('download') || link.origin !== location.origin || link.getAttribute('href')?.startsWith('#') || !app()) return;
	e.preventDefault();
	pending = link.href;
	go(link.href);
});

document.addEventListener('submit', (e) => {
	const form = e.target;
	if (!(form instanceof HTMLFormElement) || form.method !== 'get' || !app()) return;
	e.preventDefault();
	const query = new URLSearchParams(/** @type {any} */ (new FormData(form))).toString();
	pending = `${new URL(form.action).pathname}?${query}`;
	go(pending);
});

addEventListener('popstate', () => { pending = location.href; go(location.href); });

if (app()) {
	arrived();
	const events = new EventSource('/events');
	events.onmessage = (e) => { state = Number(e.data); refresh(); };
	events.addEventListener('log', (e) => { logged = Number(e.data); refresh(); });
	document.addEventListener('focusout', () => setTimeout(refresh));
}

document.addEventListener('click', (e) => {
	const button = e.target instanceof Element ? e.target.closest('[data-in]') : null;
	const dialog = document.getElementById('new-folder');
	const field = dialog?.querySelector('[name=in]');
	if (!(button instanceof HTMLElement) || !(field instanceof HTMLInputElement)) return;
	field.value = button.dataset.in ?? '';
	const title = dialog?.querySelector('h2');
	if (title) title.textContent = button.getAttribute('aria-label') ?? button.textContent?.trim() ?? '';
}, true);

// A dialog has done its part once its form is sent; the answer replaces the page.
document.addEventListener('submit', (e) => {
	if (e.target instanceof HTMLFormElement && !e.defaultPrevented) e.target.closest('dialog')?.close();
}, true);

document.addEventListener('click', async (e) => {
	const button = e.target instanceof Element ? e.target.closest('[data-copy]') : null;
	if (!(button instanceof HTMLElement)) return;
	let tone = 'success', message = button.dataset.copied;
	try {
		await navigator.clipboard.writeText(button.dataset.copy ?? '');
	} catch {
		tone = 'danger';
		message = button.dataset.notCopied;
	}
	document.dispatchEvent(new CustomEvent('ruta:toast', { detail: { tone, message } }));
});

/* ── Keys ── */

document.addEventListener('keydown', (e) => {
	if (!(e.target instanceof Element)) return;
	const form = e.target.closest('#compose');
	if (form instanceof HTMLFormElement && e.key === 'Enter' && !e.isComposing) {
		if (e.ctrlKey || e.metaKey) {
			e.preventDefault();
			form.requestSubmit();
		} else if (e.target.matches('input')) {
			e.preventDefault(); // Enter in the subject must not send
		}
		return;
	}
	if (e.ctrlKey || e.metaKey || e.altKey || document.querySelector('dialog[open]')) return;
	if (e.target.matches('input:not([type=checkbox]), textarea, select')) return;
	if (e.key === 'j' || e.key === 'k') {
		const rows = [...document.querySelectorAll('.r-list-link')];
		const at = rows.findIndex((a) => a.hasAttribute('aria-current') || a === document.activeElement);
		const next = rows[at < 0 ? 0 : at + (e.key === 'j' ? 1 : -1)];
		if (next instanceof HTMLElement) {
			next.scrollIntoView({ block: 'nearest' });
			next.focus();
			next.click();
		}
		return;
	}
	// The layout of the keyboard may be Ukrainian, so letters also go by place.
	const letter = /^Key/.test(e.code) ? e.code.slice(3) : '';
	const names = [e.key, e.shiftKey ? letter : letter.toLowerCase()].filter(Boolean);
	const target = [...document.querySelectorAll('[data-key]')].find((el) => names.includes(/** @type {HTMLElement} */ (el).dataset.key ?? ''));
	if (target instanceof HTMLInputElement) {
		e.preventDefault();
		target.focus();
		target.select();
	} else if (target instanceof HTMLElement) {
		e.preventDefault();
		target.click();
	}
});

/* ── HTML messages ── */

/** @param {HTMLIFrameElement} frame */
function fit(frame) {
	const page = frame.contentDocument;
	if (!page?.body) return;
	const measure = () => { frame.style.height = `${Math.ceil(page.documentElement.getBoundingClientRect().height)}px`; };
	new ResizeObserver(measure).observe(page.documentElement);
	measure();
	const note = frame.parentElement?.querySelector('.pictures');
	if (note instanceof HTMLElement) note.hidden = !page.documentElement.dataset.blocked;
}

document.addEventListener('load', (e) => {
	if (e.target instanceof HTMLIFrameElement && e.target.closest('.message-html')) fit(e.target);
}, true);
// Those that loaded before this script.
document.querySelectorAll('.message-html iframe').forEach((f) => {
	if (f instanceof HTMLIFrameElement && f.contentDocument?.readyState === 'complete') fit(f);
});

document.addEventListener('click', (e) => {
	const button = e.target instanceof Element ? e.target.closest('[data-pictures]') : null;
	const frame = button?.closest('.message-html')?.querySelector('iframe');
	if (frame) frame.src = `${frame.src}?pictures=1`;
});

/* ── Composer: saves the draft a moment after every change, one save at a time ── */

let timer = 0;
let saving = false;
let changed = false;
/** @type {File[]} what the save under way takes along */
let uploading = [];
/** @type {HTMLFormElement | undefined} what to submit once the draft is saved */
let waiting;

function save() {
	const form = document.getElementById('compose');
	if (!form || saving || !changed) return;
	changed = false;
	saving = true;
	uploading = chosen();
	form.dispatchEvent(new CustomEvent('save'));
	// The answer replaces the list of files, so a removal made until then would
	// be lost.
	document.getElementById('draft-files')?.setAttribute('inert', '');
}

/** @returns {HTMLInputElement | null} */
const picker = () => document.querySelector('#compose input[type=file]');
const chosen = () => [...picker()?.files ?? []];

function saved() {
	// The files are in the list now. A choice made meanwhile stays for the next save.
	const field = picker();
	const files = chosen();
	if (field && files.length === uploading.length && files.every((f, i) => f === uploading[i])) field.value = '';
	settle();
	const form = waiting;
	waiting = undefined;
	if (form?.isConnected) form.requestSubmit();
	else if (changed) later();
}

function failed() {
	const message = document.getElementById('compose')?.dataset.failed;
	document.dispatchEvent(new CustomEvent('ruta:toast', { detail: { tone: 'danger', message } }));
	settle();
	waiting = undefined;
	changed = true;
	clearTimeout(timer);
	timer = window.setTimeout(save, 10000);
}

function settle() {
	saving = false;
	document.getElementById('draft-files')?.removeAttribute('inert');
	document.querySelector('#compose .compose-actions [type=submit]')?.removeAttribute('aria-busy');
}

function later() {
	clearTimeout(timer);
	timer = window.setTimeout(save, 1000);
}

for (const type of ['input', 'change']) {
	document.addEventListener(type, (e) => {
		if (!(e.target instanceof Element) || !e.target.closest('#compose')) return;
		changed = true;
		later();
	});
}

document.addEventListener('submit', (e) => {
	if (!(e.target instanceof Element) || !e.target.matches('#compose, #discard')) return;
	if (saving) { // its answer may name files that the message needs
		e.preventDefault();
		e.stopPropagation();
		waiting = /** @type {HTMLFormElement} */ (e.target);
		return;
	}
	clearTimeout(timer);
	changed = false;
	uploading = []; // if the server refuses, the files stay chosen
	e.target.querySelector('.compose-actions [type=submit]')?.setAttribute('aria-busy', 'true');
}, true);

document.addEventListener('click', (e) => {
	const button = e.target instanceof Element ? e.target.closest('[data-remove-file]') : null;
	if (!button) return;
	button.closest('li')?.remove();
	changed = true;
	later();
});
