import { useLayoutEffect, useMemo, useRef } from "react";
import type { EditorState } from "@codemirror/state";
import type { EditorView } from "@codemirror/view";
import {
  closeSearchPanel, findNext, findPrevious, getSearchQuery, replaceAll, replaceNext, SearchQuery, setSearchQuery,
} from "@codemirror/search";
import { maxEditableBytes, utf8Size } from "./editor-file";
import { Icon } from "./ui";

type Props = {
  view: EditorView;
  state: EditorState;
  mode: { replace: boolean };
  readOnly: boolean;
};

export function EditorSearch({ view, state, mode, readOnly }: Props) {
  const find = useRef<HTMLTextAreaElement>(null);
  const replace = useRef<HTMLTextAreaElement>(null);
  const query = getSearchQuery(state);
  const count = useMemo(() => {
    if (!query.valid) return 0;
    const cursor = query.getCursor(state.doc);
    let total = 0;
    while (!cursor.next().done) total++;
    return total;
  }, [state.doc, query.search, query.caseSensitive]);
  // Bound the expansion before CodeMirror constructs a change for every match.
  const tooLarge = count * utf8Size(query.replace) > maxEditableBytes;

  useLayoutEffect(() => {
    const input = mode.replace && getSearchQuery(view.state).valid ? replace.current : find.current;
    input?.focus();
    input?.select();
  }, [view, mode]);

  function update(change: { search?: string; caseSensitive?: boolean; replace?: string }) {
    const next = new SearchQuery({ ...query, ...change });
    const effects = setSearchQuery.of(next);
    if (next.valid && change.replace === undefined) {
      const start = view.state.selection.main.from;
      let match = next.getCursor(view.state, start).next();
      if (match.done && start) match = next.getCursor(view.state).next();
      if (!match.done) {
        const { from, to } = match.value;
        view.dispatch({ effects, selection: { anchor: from, head: to }, scrollIntoView: true });
        return;
      }
    }
    view.dispatch({ effects });
  }

  return <div className="editor-search" role="search" aria-label="在文件中查找">
    <div>
      <textarea ref={find} rows={1} aria-label="查找内容" placeholder="查找内容" spellCheck={false} autoComplete="off"
        value={query.search} onChange={event => update({ search: event.target.value })}
        onKeyDown={event => {
          if (event.key !== "Enter" || event.nativeEvent.isComposing) return;
          event.preventDefault();
          if (count) (event.shiftKey ? findPrevious : findNext)(view);
        }} />
      <span role="status">{query.valid && (count ? count + " 处" : "无匹配")}</span>
      <button className="icon-button" title="区分大小写" aria-label="区分大小写" aria-pressed={query.caseSensitive}
        onClick={() => update({ caseSensitive: !query.caseSensitive })}>Aa</button>
      <button className="icon-button" title="上一个 (Shift+Enter)" aria-label="上一个" disabled={!count}
        onClick={() => findPrevious(view)}><Icon name="arrow-up" size={16} /></button>
      <button className="icon-button" title="下一个 (Enter)" aria-label="下一个" disabled={!count}
        onClick={() => findNext(view)}><Icon name="arrow-down" size={16} /></button>
      <button className="icon-button" title="关闭查找 (Esc)" aria-label="关闭查找"
        onClick={() => closeSearchPanel(view)}><Icon name="x" size={16} /></button>
    </div>
    {mode.replace && <div>
      <textarea ref={replace} rows={1} aria-label="替换为" placeholder="替换为" spellCheck={false} autoComplete="off"
        value={query.replace} onChange={event => update({ replace: event.target.value })}
        onKeyDown={event => {
          if (event.key !== "Enter" || event.nativeEvent.isComposing) return;
          event.preventDefault();
          if (count && !readOnly) replaceNext(view);
        }} />
      <button className="button" disabled={readOnly || !count}
        onClick={() => { replaceNext(view); replace.current?.focus(); }}>替换当前</button>
      <button className="button" disabled={readOnly || !count || tooLarge}
        onClick={() => { replaceAll(view); view.focus(); }}>全部替换</button>
    </div>}
    {mode.replace && tooLarge && <span role="alert">全部替换将超过 256 KiB，请缩短替换内容。</span>}
  </div>;
}
