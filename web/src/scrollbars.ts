export function trackScrollbars() {
  const timers = new Map<Element, number>();

  function onScroll(event: Event) {
    const target = event.target === document ? document.documentElement : event.target;
    if (!(target instanceof Element)) return;

    const previous = timers.get(target);
    if (previous === undefined) target.setAttribute("data-scrolling", "");
    else window.clearTimeout(previous);

    timers.set(target, window.setTimeout(() => {
      target.removeAttribute("data-scrolling");
      timers.delete(target);
    }, 700));
  }

  // Element scroll events don't bubble, including those inside native dialogs.
  document.addEventListener("scroll", onScroll, { capture: true, passive: true });
  return () => {
    document.removeEventListener("scroll", onScroll, true);
    for (const [target, timer] of timers) {
      window.clearTimeout(timer);
      target.removeAttribute("data-scrolling");
    }
  };
}
