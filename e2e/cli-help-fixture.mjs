// t3go exposes a subset of the official CLI.
export function supportedHelp(text) {
  return text.replace(/ A T3 Connect device's session [^\n]+/g, "")
    .replaceAll("its T3 Connect, Tailscale, LAN or loopback address", "its Tailscale, LAN or loopback address")
    .replaceAll("Run T3 Code in this terminal and open it in your browser.", "Run the T3 Code API server in this terminal.")
    .replace(/^  --(?:wizard|completions) .*\n/gm, "")
    .replace(/^  connect-device +.*\n/gm, "");
}
