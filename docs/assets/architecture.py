# Source for architecture.svg and architecture-dark.svg: python3 architecture.py <outdir>, then export_svg.py --system-fonts (diagram-design skill, profile ethankane).
import sys

SKINS = {
    "light": dict(paper="#e9ecec", panel="#f4f7f7", ink="#15181a", muted="#484d4e", soft="#646a6a",
                  accent="#4a6b44", tint="rgba(74,107,68,0.10)", link="#3b5a78", rgb="21,24,26"),
    "dark": dict(paper="#131316", panel="#1a1b1f", ink="#e8e9e6", muted="#9d9f9a", soft="#878a84",
                 accent="#a9c4a0", tint="rgba(169,196,160,0.12)", link="#8fb2cf", rgb="232,233,230"),
}
SANS = "'Archivo', 'Helvetica Neue', Arial, system-ui, sans-serif"
MONO = "'IBM Plex Mono', ui-monospace, Menlo, monospace"
W, H = 960, 568


def render(skin, slug):
    c = SKINS[skin]
    a = lambda o: f"rgba({c['rgb']},{o})"
    out = []
    e = out.append

    def zone(x, y, w, h, label):
        e(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="8" fill="{a(0.02)}" stroke="{a(0.14)}" stroke-width="0.8"/>')
        lw = int(len(label) * 7 * 0.62 + len(label) * 1.0 + 16)
        e(f'<rect x="{x+12}" y="{y+4}" width="{lw}" height="12" rx="2" fill="{c["paper"]}"/>')
        e(f'<text x="{x+12+lw/2}" y="{y+13}" fill="{c["soft"]}" font-size="7" font-family="{MONO}" '
          f'text-anchor="middle" letter-spacing="0.14em">{label}</text>')

    def node(x, y, w, h, tag, name, sub, kind):
        fill, stroke, dash = {
            "focal": (c["tint"], c["accent"], ""),
            "backend": (c["panel"], c["ink"], ""),
            "store": (a(0.05), c["muted"], ""),
            "external": (a(0.03), a(0.30), ""),
            "input": (a(0.06), c["soft"], ""),
        }[kind]
        tagc = c["accent"] if kind == "focal" else c["muted"]
        e(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="6" fill="{c["paper"]}"/>')
        e(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="6" fill="{fill}" stroke="{stroke}" stroke-width="1"{dash}/>')
        tw = max(28, int(len(tag) * 7 * 0.62 + len(tag) * 0.6 + 12))
        e(f'<rect x="{x+8}" y="{y+6}" width="{tw}" height="12" rx="2" fill="none" stroke="{tagc}" stroke-opacity="0.5" stroke-width="0.8"/>')
        e(f'<text x="{x+8+tw/2}" y="{y+15}" fill="{tagc}" font-size="7" font-family="{MONO}" '
          f'text-anchor="middle" letter-spacing="0.08em">{tag}</text>')
        cx, cy = x + w / 2, y + h / 2
        e(f'<text x="{cx}" y="{cy+4}" fill="{c["ink"]}" font-size="12" font-weight="600" font-family="{SANS}" text-anchor="middle">{name}</text>')
        e(f'<text x="{cx}" y="{cy+18}" fill="{c["muted"]}" font-size="9" font-family="{MONO}" text-anchor="middle">{sub}</text>')

    def path(d, kind="muted", dashed=False):
        col, mk = {"muted": (c["muted"], "arrow"), "accent": (c["accent"], "arrow-accent"),
                   "link": (c["link"], "arrow-link")}[kind]
        sw = "1" if dashed else ("1.6" if kind == "accent" else "1.2")
        da = ' stroke-dasharray="4,3"' if dashed else ""
        e(f'<path d="{d}" fill="none" stroke="{col}" stroke-width="{sw}"{da} marker-end="url(#{slug}-{mk})"/>')

    def label(cx, y, text, color=None):
        w = int(len(text) * 8 * 0.62 + len(text) * 0.5 + 12)
        e(f'<rect x="{cx-w/2}" y="{y}" width="{w}" height="12" rx="2" fill="{c["paper"]}"/>')
        e(f'<text x="{cx}" y="{y+9}" fill="{color or c["soft"]}" font-size="8" font-family="{MONO}" '
          f'text-anchor="middle" letter-spacing="0.06em">{text}</text>')

    # background
    e(f'<rect width="{W}" height="{H}" fill="{c["paper"]}"/>')
    # zones
    zone(40, 120, 192, 340, "CI RUNNER")
    zone(288, 120, 408, 340, "HUB CLUSTER")
    zone(744, 120, 176, 340, "SPOKE CELLS")

    # arrows (before nodes)
    path("M 216,189 H 320", "muted")                        # OIDC JWT
    label(268, 169, "OIDC JWT")
    path("M 320,211 H 216", "muted", dashed=True)           # response
    label(268, 217, "CELL + TOKEN")
    path("M 400,168 V 88", "link", dashed=True)             # JWKS
    label(428, 98, "JWKS", c["link"])
    path("M 480,200 H 520", "muted")                        # API -> mint
    path("M 592,232 V 288", "muted", dashed=True)           # mint -> audit
    label(628, 254, "RECORD")
    path("M 400,232 V 384", "muted")                        # API reads registry
    label(428, 302, "READ")
    # heartbeats: three cells into the registry, nested so no stroke crosses
    path("M 760,196 H 720 Q 712,196 712,204 V 390 Q 712,398 704,398 H 664", "muted", dashed=True)
    path("M 760,304 H 736 Q 728,304 728,312 V 404 Q 728,412 720,412 H 664", "muted", dashed=True)
    path("M 760,426 H 664", "muted", dashed=True)
    label(712, 432, "HEARTBEAT")
    # deploy path: pipeline straight to the placed cell, with only the minted token
    path("M 200,232 V 472 Q 200,480 208,480 H 824 Q 832,480 832,472 V 440", "accent")
    label(516, 486, "KUBECTL APPLY", c["accent"])

    # nodes
    node(320, 32, 160, 56, "IDP", "OIDC issuer", "CI platform JWKS", "external")
    node(56, 168, 160, 64, "CI", "Deploy pipeline", "cellcast place --ttl 15m", "input")
    node(320, 168, 160, 64, "API", "Placement API", "authn · policy · score", "backend")
    node(520, 168, 144, 64, "MINT", "Token mint", "TokenRequest, 15m", "focal")
    node(520, 288, 144, 56, "LOG", "Audit trail", "who · where · ttl", "store")
    node(320, 384, 344, 56, "CRD", "Cluster registry", "Cluster · PlacementPolicy · TrustConfig", "store")
    node(760, 168, 144, 56, "CELL", "prod-use1", "cellcast-agent", "backend")
    node(760, 276, 144, 56, "CELL", "staging-euw1", "cellcast-agent", "backend")
    node(760, 384, 144, 56, "CELL", "prod-euw1", "cellcast-agent · placed", "backend")

    # callout
    for i, t in enumerate(["Nothing is stored.", "The token expires", "before the build log", "finishes uploading."]):
        e(f'<text x="56" y="{300+i*18}" fill="{c["muted"]}" font-size="14" font-style="italic" font-family="{SANS}">{t}</text>')

    # legend
    ly = 532
    e(f'<line x1="40" y1="{ly-16}" x2="{W-40}" y2="{ly-16}" stroke="{a(0.12)}" stroke-width="0.8"/>')
    e(f'<text x="40" y="{ly+4}" fill="{c["muted"]}" font-size="8" font-family="{MONO}" letter-spacing="0.14em">LEGEND</text>')
    items = [(96, "accent", False, "deploy, token only"), (272, "muted", False, "request"),
             (388, "muted", True, "async or response"), (556, "link", True, "external call")]
    for x, kind, dashed, text in items:
        path(f"M {x},{ly} H {x+28}", kind, dashed)
        e(f'<text x="{x+36}" y="{ly+3}" fill="{c["muted"]}" font-size="9" font-family="{MONO}">{text}</text>')
    x = 700
    e(f'<rect x="{x}" y="{ly-6}" width="20" height="12" rx="3" fill="{c["tint"]}" stroke="{c["accent"]}"/>')
    e(f'<text x="{x+28}" y="{ly+3}" fill="{c["muted"]}" font-size="9" font-family="{MONO}">the only component that can mint</text>')

    marker = lambda mid, col: (f'<marker id="{slug}-{mid}" markerWidth="8" markerHeight="6" refX="7" refY="3" orient="auto">'
                               f'<polygon points="0 0, 8 3, 0 6" fill="{col}"/></marker>')
    svg = (f'<svg viewBox="0 0 {W} {H}" xmlns="http://www.w3.org/2000/svg" role="img" '
           f'aria-labelledby="{slug}-title {slug}-desc">\n'
           f'<title id="{slug}-title">cellcast placement and credential path</title>\n'
           f'<desc id="{slug}-desc">A CI pipeline trades its OIDC identity token for a cell choice and a short-lived '
           f'scoped token minted by the cellcast hub, then deploys to that cell with only that token; '
           f'spoke agents report capacity by heartbeat and nothing is stored.</desc>\n'
           f'<defs>{marker("arrow", c["muted"])}{marker("arrow-accent", c["accent"])}{marker("arrow-link", c["link"])}</defs>\n'
           + "\n".join(out) + "\n</svg>")
    return f"""<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>cellcast architecture</title>
<link href="https://fonts.googleapis.com/css2?family=Archivo:ital,wdth,wght@0,62..125,400..700;1,62..125,400&family=IBM+Plex+Mono:wght@400;500;600&display=swap" rel="stylesheet">
<style>
*, *::before, *::after {{ box-sizing: border-box; margin: 0; padding: 0; }}
body {{ font-family: {SANS}; background: {c["paper"]}; color: {c["ink"]}; min-height: 100vh;
  display: flex; align-items: center; justify-content: center; padding: 3rem 2rem; }}
.frame {{ max-width: 1320px; width: 100%; }}
.diagram-container {{ width: 100%; overflow-x: auto; }}
.eyebrow {{ font-family: {MONO}; font-size: 0.66rem; font-weight: 500; letter-spacing: 0.18em;
  text-transform: uppercase; color: {c["muted"]}; margin-bottom: 0.5rem; }}
h1 {{ font-family: {SANS}; font-stretch: 87.5%; text-transform: uppercase; font-weight: 600;
  font-size: 1.75rem; letter-spacing: 0.01em; margin-bottom: 1.5rem; }}
svg {{ width: 100%; min-width: {W}px; display: block; }}
@media print {{ .diagram-container {{ overflow-x: visible; }} svg {{ min-width: 0; }} }}
</style>
</head>
<body>
<div class="frame">
<p class="eyebrow">Architecture · cellcast</p>
<h1>Placement and credential path</h1>
<div class="diagram-container">
{svg}
</div>
</div>
</body>
</html>
"""


if __name__ == "__main__":
    outdir = sys.argv[1]
    for skin in SKINS:
        slug = "cellcast-architecture" + ("" if skin == "light" else "-dark")
        open(f"{outdir}/{slug}.html", "w").write(render(skin, slug))
