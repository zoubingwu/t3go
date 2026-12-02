// Locate within the same isolated world as the latest snapshot.
function t3ActionTarget(args, validRefs) {
  const locator = args.locator ?? args.selector;
  let element;
  if (locator) {
    const ref = /^\s*aria-ref\s*=\s*(\S+)\s*$/.exec(locator);
    if (ref) {
      element = validRefs && globalThis.t3AriaRefs?.get(ref[1]);
      if (!element?.isConnected)
        return {
          error:
            "This element ref is stale or belongs to another tab. Take a fresh snapshot and use its locator.",
        };
    } else {
      const matches = document.querySelectorAll(locator.replace(/^css=/, ""));
      if (args.action !== "wait_for" && matches.length > 1)
        return { error: "The locator matches more than one element." };
      element = matches[0];
    }
  }
  if (args.action === "wait_for")
    return {
      ready:
        (!locator || !!element) &&
        (!args.text || (document.body?.innerText ?? "").includes(args.text)) &&
        (!args.urlIncludes || location.href.includes(args.urlIncludes)),
    };
  if (locator && !element) return { ready: false };
  if (args.action === "upload") {
    if (!(element instanceof HTMLInputElement) || element.type !== "file")
      return { error: "The target is not a file input." };
    if (!element.multiple && args.paths.length > 1)
      return { error: "This file picker accepts one file." };
    globalThis.t3UploadInput = element;
    return { ready: true };
  }
  if (args.action === "scroll") {
    (element ?? window).scrollBy(args.deltaX ?? 0, args.deltaY ?? 0);
    return { ready: true };
  }
  if (args.action === "type") {
    element ??= document.activeElement;
    if (
      !element ||
      !(
        element.matches(
          "input:not(:disabled):not(:read-only),textarea:not(:disabled):not(:read-only)",
        ) || element.isContentEditable
      )
    )
      return { error: "The target is not an editable field." };
    element.focus();
    if (args.clear) {
      if (typeof element.select === "function") element.select();
      else {
        const range = document.createRange();
        range.selectNodeContents(element);
        const selection = getSelection();
        selection.removeAllRanges();
        selection.addRange(range);
      }
    }
    return { ready: true };
  }
  if (args.action === "select") {
    if (!(element instanceof HTMLSelectElement))
      return { error: "The target is not a native select." };
    const choices = args.values.map((value) =>
      [...element.options].find((o) => o.value === value || o.label === value),
    );
    if (choices.some((o) => !o)) return { ready: false };
    if (!element.multiple && choices.length > 1)
      return { error: "The select accepts one value." };
    element.selectedIndex = -1;
    for (const opt of choices) opt.selected = true;
    element.dispatchEvent(new Event("input", { bubbles: true }));
    element.dispatchEvent(new Event("change", { bubbles: true }));
    return {
      ready: true,
      selected: [...element.selectedOptions].map((o) => o.value),
    };
  }
  if (!element) return { ready: true, x: args.x, y: args.y };
  element.scrollIntoView({
    block: "center",
    inline: "center",
    behavior: "instant",
  });
  const rect = element.getBoundingClientRect();
  const x = (Math.max(0, rect.left) + Math.min(innerWidth, rect.right)) / 2,
    y = (Math.max(0, rect.top) + Math.min(innerHeight, rect.bottom)) / 2;
  const hit = element.getRootNode().elementFromPoint(x, y);
  return {
    ready:
      rect.width > 0 &&
      rect.height > 0 &&
      (element === hit || element.contains(hit)) &&
      !element.matches(":disabled"),
    x,
    y,
  };
}
