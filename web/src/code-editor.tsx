import { useImperativeHandle, useLayoutEffect, useRef, useState, type Ref } from "react";
import { createPortal } from "react-dom";
import { Compartment, EditorState } from "@codemirror/state";
import { EditorView, highlightActiveLine, highlightActiveLineGutter, keymap, lineNumbers } from "@codemirror/view";
import { defaultKeymap, history, historyKeymap } from "@codemirror/commands";
import { closeSearchPanel, getSearchQuery, openSearchPanel, search } from "@codemirror/search";
import { StreamLanguage, syntaxHighlighting } from "@codemirror/language";
import { classHighlighter, tagHighlighter, tags } from "@lezer/highlight";
import { shell } from "@codemirror/legacy-modes/mode/shell";
import { python } from "@codemirror/legacy-modes/mode/python";
import { powerShell } from "@codemirror/legacy-modes/mode/powershell";
import { javascript, json, typescript } from "@codemirror/legacy-modes/mode/javascript";
import { ruby } from "@codemirror/legacy-modes/mode/ruby";
import { perl } from "@codemirror/legacy-modes/mode/perl";
import { lua } from "@codemirror/legacy-modes/mode/lua";
import { go } from "@codemirror/legacy-modes/mode/go";
import { rust } from "@codemirror/legacy-modes/mode/rust";
import { c, cpp, csharp, java } from "@codemirror/legacy-modes/mode/clike";
import { standardSQL } from "@codemirror/legacy-modes/mode/sql";
import { html, xml } from "@codemirror/legacy-modes/mode/xml";
import { css } from "@codemirror/legacy-modes/mode/css";
import { yaml } from "@codemirror/legacy-modes/mode/yaml";
import { toml } from "@codemirror/legacy-modes/mode/toml";
import { properties } from "@codemirror/legacy-modes/mode/properties";
import { dockerFile } from "@codemirror/legacy-modes/mode/dockerfile";
import { nginx } from "@codemirror/legacy-modes/mode/nginx";
import type { fileLanguage } from "./editor-file";
import { EditorSearch } from "./editor-search";

const parsers = {
  Shell: shell, Python: python, PowerShell: powerShell, JavaScript: javascript, TypeScript: typescript,
  Ruby: ruby, Perl: perl, Lua: lua, Go: go, Rust: rust, Java: java, C: c, "C++": cpp, "C#": csharp,
  SQL: standardSQL, HTML: html, XML: xml, CSS: css, JSON: json, YAML: yaml, TOML: toml,
  Properties: properties, Dockerfile: dockerFile, Nginx: nginx, 纯文本: null,
};

const access = new Compartment();
const extraColors = tagHighlighter([
  { tag: tags.standard(tags.variableName), class: "tok-builtin" },
  { tag: tags.tagName, class: "tok-keyword" },
  { tag: tags.attributeName, class: "tok-propertyName" },
]);

export type Source = {
  initialValue: string;
  language: ReturnType<typeof fileLanguage>;
};

export type EditorActions = {
  focus: () => void;
  openSearch: (replace: boolean) => void;
  closeSearch: () => boolean;
};

type Props = {
  ref: Ref<EditorActions>;
  source: Source;
  readOnly: boolean;
  onChange: (value: string) => void;
};

// The owner replaces the source on a successful read. Saving only changes
// the read-only facet, leaving the selection, scroll position and undo history intact.
export default function CodeEditor({ ref, source, readOnly, onChange }: Props) {
  const host = useRef<HTMLDivElement>(null);
  const view = useRef<EditorView | null>(null);
  const [panel, setPanel] = useState<{ dom: HTMLElement; editor: EditorView; state: EditorState }>();
  const [mode, setMode] = useState({ replace: false });
  useImperativeHandle(ref, () => ({
    focus: () => view.current?.focus(),
    openSearch(replace) {
      openSearchPanel(view.current!);
      setMode({ replace });
    },
    closeSearch: () => closeSearchPanel(view.current!),
  }), []);

  useLayoutEffect(() => {
    const parser = parsers[source.language];
    const editor = new EditorView({
      parent: host.current!,
      doc: source.initialValue,
      extensions: [
        EditorView.contentAttributes.of({
          "aria-label": "文件内容", "aria-multiline": "true", spellcheck: "false",
          autocapitalize: "off", autocomplete: "off", autocorrect: "off",
        }),
        lineNumbers(), highlightActiveLineGutter(), highlightActiveLine(),
        history(), keymap.of([...defaultKeymap, ...historyKeymap]),
        search({
          literal: true, caseSensitive: true,
          createPanel(editor) {
            const dom = document.createElement("div");
            const sync = () => setPanel({ dom, editor, state: editor.state });
            return {
              dom, top: true, mount: sync,
              update({ state, startState, docChanged }) {
                if (docChanged || getSearchQuery(state) !== getSearchQuery(startState)) sync();
              },
              destroy() { setPanel(undefined); },
            };
          },
        }),
        parser ? StreamLanguage.define(parser) : [],
        syntaxHighlighting(classHighlighter), syntaxHighlighting(extraColors),
        access.of(EditorState.readOnly.of(false)),
        EditorView.updateListener.of(update => {
          if (update.docChanged) onChange(update.state.doc.toString());
        }),
      ],
    });
    view.current = editor;
    return () => { view.current = null; editor.destroy(); };
  }, [source, onChange]);

  useLayoutEffect(() => {
    const editor = view.current!;
    if (editor.state.readOnly !== readOnly) {
      editor.dispatch({ effects: access.reconfigure(EditorState.readOnly.of(readOnly)) });
    }
  }, [readOnly, source, onChange]);

  return <div className="code-editor" ref={host}>
    {panel && createPortal(
      <EditorSearch view={panel.editor} state={panel.state} mode={mode} readOnly={readOnly} />, panel.dom,
    )}
  </div>;
}
