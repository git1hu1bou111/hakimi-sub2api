"""Build a BEpusdt external checkout from a clean, pinned static/checkout tree."""
import argparse
import hashlib
from pathlib import Path
import re
import shutil


def blob(data):
    return hashlib.sha1(b"blob %d\0" % len(data) + data).hexdigest()


def render(src, dest):
    base = Path(__file__).resolve().parent
    view = Path("official/views/checkout.html")
    js = Path("official/assets/js/checkout.js")
    source = (src / view).read_bytes()
    if (blob(source) != "3debcecf83b30c960d2486942e1e1ae4cb43d18f" or
            blob((src / js).read_bytes()) != "895da0fb7756ba8a5ba0144f62a7f470e57570fd"):
        raise SystemExit("Unexpected upstream template or JS. Review compatibility before upgrading.")
    if dest.exists() or dest.is_symlink() or src.resolve() in dest.resolve().parents:
        raise SystemExit("Choose a fresh destination outside the upstream tree.")
    if any(p.is_symlink() for p in src.rglob("*")):
        raise SystemExit("Use an unmodified source tree without symlinks.")

    html = source.decode("utf8")
    start = html.index('<div class="checkout-card" id="paymentStage"')
    end = html.index('<div id="cmusToast"', start)
    style, stage, script = [(base / f).read_text(encoding="utf8").strip()
                            for f in ("mint.css", "stage.html", "mint.js")]
    html = html[:start] + stage + "\n" + html[end:]
    html = html.replace("</head>", "<style>\n" + style + "\n</style>\n</head>")
    html = html.replace("</body>", "<script>\n" + script + "\n</script>\n</body>")
    ids = re.findall(r'\bid="([^"]+)"', html)
    original = re.findall(r'\bid="([^"]+)"', source.decode("utf8"))
    if len(set(ids)) != len(ids) or not set(original) <= set(ids) or "{{" in html:
        raise SystemExit("Invalid bindings or unexpected Go template directive")
    if any(word in html for word in ["DEMO5J", "qrPixels", "bepusdt.preview", "data-state="]):
        raise SystemExit("Preview controls are not production inputs")
    if not (src / "langge/checkout.json").is_file():
        raise SystemExit("The alternative template must also be present")
    shutil.copytree(src, dest)
    result = html.encode("utf8")
    (dest / view).write_bytes(result)
    print(hashlib.sha256(result).hexdigest(), view)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("upstream_checkout", type=Path)
    parser.add_argument("output_checkout", type=Path)
    args = parser.parse_args()
    render(args.upstream_checkout, args.output_checkout)
