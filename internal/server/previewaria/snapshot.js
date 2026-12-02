// Runs in an isolated Chromium world. Page scripts cannot replace this helper or its refs.
function t3CaptureSnapshot(prefix) {
  const secrets = new Set();
  function collect(root) {
    for (const el of root.querySelectorAll("*")) {
      if (el.shadowRoot) collect(el.shadowRoot);
      if (!el.matches("input, textarea") && !el.isContentEditable) continue;
      const security = getComputedStyle(el).webkitTextSecurity;
      if (el.type !== "password" && (!security || security === "none"))
        continue;
      for (const raw of [el.value, el.defaultValue, el.textContent]) {
        if (!raw?.trim()) continue;
        for (const s of [
          raw,
          raw
            .replace(/[\u200b\u00ad]/g, "")
            .trim()
            .replace(/\s+/g, " "),
        ]) {
          secrets.add(s);
          secrets.add(JSON.stringify(s).slice(1, -1));
          secrets.add(s.replaceAll("'", "''"));
        }
      }
    }
  }
  collect(document);
  function mask(text) {
    for (const value of [...secrets].sort((a, b) => b.length - a.length))
      if (value) text = text.replaceAll(value, "••••••••");
    return text;
  }
  const tree = playwrightAria.snapshot(
    document.body ?? document.documentElement,
  );
  globalThis.t3AriaRefs = new Map();
  for (const [element, ref] of tree.refs) t3AriaRefs.set(prefix + ref, element);
  const text = tree.text
    .split("\n")
    .map((line) => line.replace(/^(\s*- \/url: )["']?data:.*/i, "$1data:,…"))
    .join("\n");
  return {
    url: location.href,
    title: document.title,
    loading: document.readyState !== "complete",
    visibleText: mask(document.body?.innerText ?? "").slice(0, 20000),
    accessibilityTree: mask(text)
      .slice(0, 20000)
      .replace(/\[ref=(e\d+)\]/g, (_, ref) => "[ref=" + prefix + ref + "]"),
    width: innerWidth,
    height: innerHeight,
    ratio: devicePixelRatio,
  };
}
