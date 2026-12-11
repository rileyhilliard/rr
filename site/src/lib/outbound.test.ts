import { describe, expect, it, vi } from "vitest";
import { type OutboundProps, watchOutboundClicks } from "./outbound";

const repo = "https://github.com/rileyhilliard/rr";

function expected(
  surface: OutboundProps["surface"],
  linkKind: OutboundProps["link_kind"] = "source",
): OutboundProps {
  return {
    destination: "github",
    target_repo: "rileyhilliard/rr",
    product: "rr",
    surface,
    link_kind: linkKind,
  };
}

function setup(html: string) {
  const doc = document.implementation.createHTMLDocument();
  doc.body.innerHTML = html;
  const send = vi.fn<(props: OutboundProps) => void>();
  watchOutboundClicks(doc, send);
  return { doc, send };
}

function activate(doc: Document, selector = "a", type = "click", button = 0) {
  const target = doc.querySelector(selector);
  if (!target) throw new Error(`Missing click target: ${selector}`);
  const event = new MouseEvent(type, { bubbles: true, cancelable: true, button });
  target.dispatchEvent(event);
  return event;
}

describe("GitHub link activations", () => {
  it("sends a header star event when a child of the link is clicked", () => {
    const { doc, send } = setup(
      `<header><a href="${repo}" data-part="github-star"><span>Star</span></a></header>`,
    );
    activate(doc, "span");
    expect(send.mock.calls).toEqual([[expected("header", "star")]]);
  });

  it("recognizes a star marker on an ancestor of the link", () => {
    const { doc, send } = setup(
      `<footer data-part="github-star"><a href="${repo}">Star</a></footer>`,
    );
    activate(doc);
    expect(send.mock.calls).toEqual([[expected("footer", "star")]]);
  });

  it("sends a footer source event with the bare repo for a releases link", () => {
    const { doc, send } = setup(
      `<footer><a href="${repo}/releases?filter=latest#notes">Releases</a></footer>`,
    );
    activate(doc);
    expect(send.mock.calls).toEqual([[expected("footer")]]);
  });

  it("uses the nearest valid surface marker ahead of the header and normalizes the repo URL", () => {
    const { doc, send } = setup(`
      <header data-track-surface="product_block">
        <section data-track-surface="hero">
          <a href="https://www.github.com/RileyHilliard/RR.git/blob/main/README.md">GitHub</a>
        </section>
      </header>`);
    activate(doc);
    expect(send.mock.calls).toEqual([[expected("hero")]]);
  });

  it("falls back to the header when the nearest surface marker is invalid", () => {
    const { doc, send } = setup(`
      <header data-track-surface="hero">
        <a href="${repo}/releases/tag/v1" data-track-surface="unknown">Release</a>
      </header>`);
    activate(doc);
    expect(send.mock.calls).toEqual([[expected("header")]]);
  });

  it.for([
    { pathname: "/docs/install/", surface: "docs" },
    { pathname: "/blog/testing/", surface: "blog" },
    { pathname: "/about/", surface: "page" },
  ] as const)(
    "uses the current pathname $pathname for links without a surface marker",
    ({ pathname, surface }, { onTestFinished }) => {
      const originalUrl = location.href;
      onTestFinished(() => history.replaceState(null, "", originalUrl));
      const { doc, send } = setup(`<a href="${repo}">GitHub</a>`);
      history.replaceState(null, "", pathname);
      activate(doc);
      expect(send.mock.calls).toEqual([[expected(surface)]]);
    },
  );

  it("sends an event for a middle click and ignores a right click", () => {
    const { doc, send } = setup(`<footer><a href="${repo}">GitHub</a></footer>`);
    activate(doc, "a", "auxclick", 2);
    expect(send.mock.calls).toEqual([]);
    activate(doc, "a", "auxclick", 1);
    expect(send.mock.calls).toEqual([[expected("footer")]]);
  });

  it.each([
    { name: "an unlisted repo", href: "https://github.com/rileyhilliard/other" },
    { name: "a GitHub profile", href: "https://github.com/rileyhilliard" },
    { name: "a different host", href: "https://github.com.example.test/rileyhilliard/rr" },
    { name: "a tagged release asset", href: `${repo}/releases/download/v1/rr.tar.gz` },
    { name: "a latest release asset", href: `${repo}/releases/latest/download/rr.tar.gz` },
    { name: "an invalid URL", href: "http://[" },
  ])("ignores $name", ({ href }) => {
    const { doc, send } = setup(`<a href="${href}">Link</a>`);
    activate(doc);
    expect(send.mock.calls).toEqual([]);
  });

  it("keeps one watcher when registered again and tracks replacement content", () => {
    const { doc, send } = setup("");
    watchOutboundClicks(doc, send);
    doc.body.innerHTML = `<footer><a href="${repo}">GitHub</a></footer>`;
    activate(doc);
    expect(send.mock.calls).toEqual([[expected("footer")]]);
  });

  it("captures a click before target listeners run and leaves its default action alone", () => {
    const { doc, send } = setup(`<footer><a href="${repo}">GitHub</a></footer>`);
    doc.querySelector("a")?.addEventListener("click", (event) => event.stopPropagation());
    const event = activate(doc);
    expect(send.mock.calls).toEqual([[expected("footer")]]);
    expect(event.defaultPrevented).toBe(false);
  });

  it("ignores clicks whose target is not an element", () => {
    const { doc, send } = setup(`<a href="${repo}">GitHub</a>`);
    const target = doc.querySelector("a")?.firstChild;
    if (!target) throw new Error("Missing text node");
    expect(() => target.dispatchEvent(new MouseEvent("click", { bubbles: true }))).not.toThrow();
    expect(send.mock.calls).toEqual([]);
  });
});
