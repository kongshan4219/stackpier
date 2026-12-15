export const maxEditableBytes = 256 * 1024;
export const utf8Size = (text: string) => new TextEncoder().encode(text).byteLength;
export const normalizeNewlines = (content: string) => content.replace(/\r\n?/g, "\n");

// Prefer the file name. Launchers with no standard extension may use a shebang.
export function fileLanguage(path: string, content: string) {
  const name = path.split("/").pop()!.toLowerCase();
  if (/^(dockerfile|containerfile)(\.|$)/.test(name)) return "Dockerfile";
  if (/^\.env(\.|$)/.test(name)) return "Properties";
  if (name === "nginx.conf") return "Nginx";
  const extension = name.includes(".") ? name.split(".").pop() : "";
  switch (extension) {
    case "sh": case "bash": case "zsh": case "ksh": case "bashrc": case "zshrc": case "profile": return "Shell";
    case "py": case "pyw": case "pyi": return "Python";
    case "ps1": case "psm1": case "psd1": return "PowerShell";
    case "js": case "mjs": case "cjs": case "jsx": return "JavaScript";
    case "ts": case "mts": case "cts": case "tsx": return "TypeScript";
    case "rb": return "Ruby";
    case "pl": case "pm": return "Perl";
    case "lua": return "Lua";
    case "go": return "Go";
    case "rs": return "Rust";
    case "java": return "Java";
    case "c": case "h": return "C";
    case "cc": case "cpp": case "cxx": case "hpp": return "C++";
    case "cs": return "C#";
    case "sql": return "SQL";
    case "html": case "htm": return "HTML";
    case "xml": case "svg": return "XML";
    case "css": return "CSS";
    case "json": case "jsonc": return "JSON";
    case "yaml": case "yml": return "YAML";
    case "toml": return "TOML";
    case "ini": case "properties": case "service": case "timer": return "Properties";
    case "dockerfile": return "Dockerfile";
  }

  const first = content.slice(0, 256).split("\n", 1)[0];
  const interpreter = first.match(/^#!\s*(?:\S*\/)?(?:env\s+(?:-S\s+)?)?([\w.-]+)/)?.[1];
  if (interpreter && /^python(?:\d+(?:\.\d+)*)?$/.test(interpreter)) return "Python";
  switch (interpreter) {
    case "sh": case "dash": case "bash": case "ksh": case "zsh": return "Shell";
    case "pwsh": return "PowerShell";
    case "node": case "nodejs": return "JavaScript";
    case "ruby": return "Ruby";
    case "perl": return "Perl";
    case "lua": return "Lua";
    default: return "纯文本";
  }
}
