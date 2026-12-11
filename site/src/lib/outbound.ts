const surfaces = [
  "header",
  "hero",
  "footer",
  "docs",
  "blog",
  "product_block",
  "playground",
  "page",
] as const;

type Surface = (typeof surfaces)[number];

export type OutboundProps = {
  destination: "github";
  target_repo: string;
  product: "rr";
  surface: Surface;
  link_kind: "star" | "source";
};

const products = new Map<string, OutboundProps["product"]>([["rileyhilliard/rr", "rr"]]);

function fallbackSurface(anchor: HTMLAnchorElement): Surface {
  if (anchor.closest("header")) return "header";
  if (anchor.closest("footer")) return "footer";
  const pathname = anchor.ownerDocument.location?.pathname ?? "";
  if (pathname.startsWith("/docs")) return "docs";
  if (pathname.startsWith("/blog")) return "blog";
  return "page";
}

export function githubIntent(anchor: HTMLAnchorElement): OutboundProps | null {
  let url: URL;
  try {
    url = new URL(anchor.href);
  } catch {
    return null;
  }
  if (url.host !== "github.com" && url.host !== "www.github.com") return null;

  const [, owner, repo, section, action, assetAction] = url.pathname.split("/");
  if (!owner || !repo) return null;
  const targetRepo = `${owner.toLowerCase()}/${repo.toLowerCase().replace(/\.git$/, "")}`;
  const product = products.get(targetRepo);
  if (!product) return null;
  if (
    section === "releases" &&
    (action === "download" || (action === "latest" && assetAction === "download"))
  ) {
    return null;
  }

  const markedSurface = anchor.closest("[data-track-surface]")?.getAttribute("data-track-surface");
  const surface = surfaces.find((value) => value === markedSurface);
  return {
    destination: "github",
    target_repo: targetRepo,
    product,
    surface: surface ?? fallbackSurface(anchor),
    link_kind: anchor.closest('[data-part="github-star"]') ? "star" : "source",
  };
}

const watched = new WeakSet<Document>();

export function watchOutboundClicks(doc: Document, send: (props: OutboundProps) => void): void {
  if (watched.has(doc)) return;
  watched.add(doc);

  function onActivation(event: MouseEvent) {
    if (event.type === "auxclick" && event.button !== 1) return;
    if (!(event.target instanceof Element)) return;
    const anchor = event.target.closest("a[href]");
    if (!(anchor instanceof HTMLAnchorElement)) return;
    const props = githubIntent(anchor);
    if (props) send(props);
  }

  const options = { capture: true, passive: true };
  doc.addEventListener("click", onActivation, options);
  doc.addEventListener("auxclick", onActivation, options);
}
