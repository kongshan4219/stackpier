import { memo } from "react";
import Markdown, { type Components } from "react-markdown";
import remarkGfm from "remark-gfm";

const allowedElements = [
  "p", "br", "hr", "strong", "em", "del", "blockquote", "pre", "code", "ol", "ul", "li",
  "h1", "h2", "h3", "h4", "h5", "h6", "a", "img", "input", "table", "thead", "tbody", "tr", "th", "td",
];

const components: Components = {
  h1: "h3",
  h2: "h3",
  // Never pass through resource URLs, form controls or other attributes from the release.
  img: ({ alt }) => alt || null,
  input: ({ checked }) => checked ? "☑" : "☐",
  a({ href, children }) {
    if (!href || !/^https:\/\//i.test(href) || !URL.canParse(href)) return children;
    const url = new URL(href);
    if (url.protocol !== "https:" || url.username || url.password) return children;
    return <a href={url.href} target="_blank" rel="noopener noreferrer">{children}</a>;
  },
  table: ({ children }) => <div className="table-scroll"><table className="data-table">{children}</table></div>,
};

export default memo(function ReleaseNotes({ notes }: { notes: string }) {
  // Keep raw HTML as text. Only Markdown syntax can produce elements.
  return <Markdown allowedElements={allowedElements} components={components} remarkPlugins={[remarkGfm]}>
    {notes}
  </Markdown>;
});
