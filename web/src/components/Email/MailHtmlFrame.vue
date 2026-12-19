<script setup>
// Renders the HTML body of a received e-mail. Mail HTML is written by
// whoever sent the message, so it must never run in the panel's own page
// (the panel keeps its tokens in localStorage). It is shown in a sandboxed
// iframe instead:
//   - no allow-scripts: nothing in the mail can execute, whatever it holds;
//   - a CSP inside the frame blocks scripts, forms, frames and objects again;
//   - allow-same-origin only so the panel can read the content height and
//     size the frame; without scripts the frame cannot use that origin.
//   - links open in a new tab, outside the sandbox.
import { computed, onBeforeUnmount, ref } from 'vue';

const props = defineProps({
  html: { type: String, required: true },
  dark: { type: Boolean, default: false },
});

const frame = ref(null);
const height = ref(120);
let observer = null;

const csp = [
  "default-src 'none'",
  "img-src data: cid: https: http:",
  "style-src 'unsafe-inline'",
  "font-src data: https:",
  "form-action 'none'",
].join('; ');

const srcdoc = computed(() => {
  const fg = props.dark ? '#e2e8f0' : '#111827';
  const link = props.dark ? '#93c5fd' : '#2563eb';
  return `<!doctype html><html><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${csp}">
<base target="_blank">
<style>
html,body{margin:0;padding:0;background:transparent;color:${fg};font:14px/1.5 system-ui,-apple-system,Segoe UI,Roboto,sans-serif;overflow-wrap:anywhere}
a{color:${link}}
img,table{max-width:100%!important;height:auto}
pre{white-space:pre-wrap;max-width:100%}
blockquote,.gmail_quote{margin:.75rem 0;padding:.5rem 0 .5rem 1rem;border-left:3px solid #94a3b8;opacity:.85}
</style></head><body>${props.html}</body></html>`;
});

const resize = () => {
  const doc = frame.value?.contentDocument;
  if (!doc?.documentElement) return;
  height.value = Math.max(40, doc.documentElement.scrollHeight);
};

const onLoad = () => {
  resize();
  observer?.disconnect();
  const doc = frame.value?.contentDocument;
  if (doc?.body && typeof ResizeObserver !== 'undefined') {
    observer = new ResizeObserver(resize);
    observer.observe(doc.body);
  }
  // Images load after the document: size again once they are in.
  doc?.querySelectorAll('img').forEach((img) => img.addEventListener('load', resize));
};

onBeforeUnmount(() => observer?.disconnect());
</script>

<template>
  <iframe
    ref="frame"
    class="w-full border-0 block"
    :style="{ height: height + 'px' }"
    sandbox="allow-same-origin allow-popups allow-popups-to-escape-sandbox"
    referrerpolicy="no-referrer"
    :srcdoc="srcdoc"
    title="message"
    @load="onLoad"
  />
</template>
