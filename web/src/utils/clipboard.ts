function execCommandCopy(text: string): boolean {
  if (typeof document === "undefined" || typeof document.execCommand !== "function" || !document.body) {
    return false;
  }
  const active = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  const host = active?.closest?.('[role="dialog"], .ant-drawer, .ant-modal') ?? document.body;
  const textarea = document.createElement("textarea");
  textarea.value = text;
  textarea.setAttribute("readonly", "");
  textarea.style.position = "fixed";
  textarea.style.top = "0";
  textarea.style.left = "0";
  textarea.style.width = "1px";
  textarea.style.height = "1px";
  textarea.style.opacity = "0";
  textarea.style.pointerEvents = "none";

  host.appendChild(textarea);
  try {
    textarea.focus({ preventScroll: true });
    textarea.select();
    textarea.setSelectionRange(0, text.length);
    return document.execCommand("copy");
  } catch {
    return false;
  } finally {
    textarea.remove();
    active?.focus?.({ preventScroll: true });
  }
}

/**
 * Copies text to the clipboard. Uses the Async Clipboard API in secure contexts
 * and falls back synchronously inside the user gesture to execCommand for
 * plain-HTTP LAN origins or restricted browsers.
 */
export async function copyTextToClipboard(text: string): Promise<boolean> {
  const secure = typeof window === "undefined" || window.isSecureContext !== false;
  if (secure && typeof navigator !== "undefined" && typeof navigator.clipboard?.writeText === "function") {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      return execCommandCopy(text);
    }
  }
  return execCommandCopy(text);
}
