"""Offline regression for a built BEpusdt checkout tree, with no payment traffic."""
import argparse
import os
import re
import sys
from collections import Counter
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import urlsplit

import cv2
import numpy as np
from playwright.sync_api import expect, sync_playwright

ORIGIN = "https://checkout.invalid"
TRADE = "offline-qa-trade-0001"
PATH = "/pay/checkout/" + TRADE
ASSETS = "/checkout/official/assets/"
API = "/api/v1/pay/"
CREATED = 1704153600
ORDER_ID = "qa_mock_20240102_00123456789"
MERCHANT = "https://merchant.invalid/back?order=qa%2B1&next=%2Fcart%3Fa%3D1%26b%3D2#qa"
FINAL = "https://merchant.invalid/result?next=%2Fok%3Fx%3D1%26y%3D2&v=1%2B2#paid"
TX = "https://explorer.invalid/tx/qa00000000000000000000001?view=transaction"
NETWORKS = {
    "BSC": ("BEP20", "51.230010"),
    "Tron": ("TRC20", "0.000001"),
    "Ethereum": ("ERC20", "12345.678901"),
    "Polygon": ("Polygon", "47.000009"),
}
MIME = {".html": "text/html", ".css": "text/css", ".js": "application/javascript",
        ".svg": "image/svg+xml", ".json": "application/json"}
MOCK_CLIPBOARD = """
window.qaCopies = [];
Object.defineProperty(navigator,'clipboard',{value:{
  writeText: async text => {window.qaCopies.push(String(text))}
}});
const nativeExec = document.execCommand.bind(document);
document.execCommand = (cmd,...args) => {
  if (cmd.toLowerCase() !== 'copy') return nativeExec(cmd,...args);
  window.qaCopies.push(document.activeElement.value ?? String(getSelection()));
  return true;
};
"""


def check(ok, message):
    if not ok:
        raise AssertionError(message)


def address(network):
    # Impossible payment addresses, including invalid base58 / hex characters.
    return "T0" + "aB2C" * 8 if network == "Tron" else ("0xQA" + network).ljust(42, "f")


def method(network):
    name, amount = NETWORKS[network]
    return dict(network=network, currency="USDT", token_net_name=name, actual_amount=amount)


class Scenario:
    def __init__(self, browser, files, network, width, *, status=1, ttl=720, reselect=True):
        self.files, self.network = files, network
        self.status, self.ttl, self.reselect = status, ttl, reselect
        self.update_to = None
        self.posts = []
        self.gets = Counter()
        self.errors = []
        self.context = browser.new_context(offline=True, service_workers="block", locale="zh-CN",
                                           viewport={"width": width, "height": 820})
        self.context.route("**/*", self.route)
        self.context.route_web_socket("**/*", self.deny_socket)
        self.context.add_init_script(MOCK_CLIPBOARD)
        self.context.on("weberror", lambda error: self.errors.append(str(error.error)))
        self.page = self.context.new_page()
        self.page.set_default_timeout(3000)
        self.page.clock.install(time=datetime.fromtimestamp(CREATED - 3600, timezone.utc))
        self.page.clock.pause_at(datetime.fromtimestamp(CREATED, timezone.utc))

    def order(self):
        n = self.network
        return dict(trade_id=TRADE, order_id=ORDER_ID, status=self.status, created_at=CREATED,
                    expired_at=CREATED + self.ttl, money="367.90", fiat="CNY", reselect=self.reselect,
                    token=address(n) if n else "", trade_type="usdt." + n.lower() if n else "",
                    network=dict(name=n, crypto="USDT") if n else None,
                    selected_payment=method(n) if n else None,
                    actual_amount=NETWORKS[n][1] if n else "",
                    redirect_url=FINAL if self.status in (2, 4) else MERCHANT,
                    trade_url=TX if self.status == 2 else "",
                    notify_url="https://merchant.invalid/never-call")

    def deny_socket(self, socket):
        self.errors.append("Unexpected websocket")
        socket.close()

    def route(self, route):
        req = route.request
        url = urlsplit(req.url)
        path = url.path
        same_site = url.scheme == "https" and url.netloc == "checkout.invalid"
        if same_site and req.method == "GET":
            self.gets[path] += 1
            if path == PATH and not url.query:
                return route.fulfill(body=self.files["index.html"], content_type="text/html; charset=utf-8")
            if path.startswith(ASSETS):
                asset = path[len(ASSETS):]
                if asset in self.files and Path(asset).suffix in MIME:
                    return route.fulfill(body=self.files[asset], content_type=MIME[Path(asset).suffix])
        if same_site and req.method == "POST" and path.startswith(API) and not url.query:
            action = path[len(API):]
            self.posts.append(action)
            expected = {"trade_id": TRADE}
            if action == "update-order" and self.update_to:
                expected.update(currency="USDT", network=self.update_to)
            try:
                correct = req.post_data_json == expected and req.headers["content-type"].startswith("application/json")
            except Exception:
                correct = False
            if correct:
                if action == "info":
                    return route.fulfill(json={"status_code": 200, "data": self.order()})
                if action == "methods":
                    return route.fulfill(json={"status_code": 200, "data": {
                        "methods": [method(n) for n in NETWORKS], "network_sort": ",".join(NETWORKS)}})
                if action == "update-order" and self.update_to:
                    self.network, self.update_to = self.update_to, None
                    return route.fulfill(json={"status_code": 200, "data": {"payment_url": ORIGIN + PATH}})
        self.errors.append("Blocked unexpected request or payload: " + req.method + " " +
                           (path if same_site else "[external origin]"))
        route.abort("blockedbyclient")

    def verify(self, expected):
        check(not self.errors, "; ".join(self.errors))
        check(self.posts == expected, f"POSTs {self.posts} expected {expected}")
        count = 1 + expected.count("update-order")
        for path in (PATH, ASSETS + "js/checkout.js", ASSETS + "css/checkout.css"):
            check(self.gets[path] == count, f"Unexpected resource count for {path}: {self.gets[path]}")
        check(self.page.url == ORIGIN + PATH and len(self.context.pages) == 1, "Unexpected navigation")

    def goto(self):
        self.page.goto(ORIGIN + PATH)
        check(self.page.evaluate("!navigator.onLine"), "Browser must stay offline")

    def modal(self, selector):
        loc = self.page.locator
        for name in ("#confirmingModal", "#successModal", "#canceledModal", "#timeoutModal"):
            if name == selector:
                expect(loc(name)).to_be_visible()
            else:
                expect(loc(name)).to_be_hidden()

    def copy(self, selector, expected):
        self.page.evaluate("window.qaCopies = []")
        self.page.locator(selector).click()
        check(self.page.evaluate("window.qaCopies") == [expected], f"Wrong copy or duplicate handler: {selector}")

    def link(self, selector, url):
        link = self.page.locator(selector)
        expect(link).to_have_attribute("href", url)
        link.click(trial=True)  # Test that no overlay blocks interaction. Never visit the link.

    def payment(self):
        loc = self.page.locator
        n = self.network
        label, amount = NETWORKS[n]
        expect(loc("#paymentStage")).to_be_visible()
        expect(loc("#selectionStage")).to_be_hidden()
        self.modal(None)
        for selector, value in [("#orderMoneyQ", "367.90"), ("#orderFiatQ", "CNY"),
                                ("#orderIdQ", ORDER_ID), ("#walletAddress", address(n))]:
            expect(loc(selector)).to_have_text(value)
        expect(loc("#walletAddress")).to_be_visible()
        expect(loc("#payAmountQ")).to_be_visible()
        expect(loc("#payAmountQ")).to_have_text(re.compile(r"^\s*" + re.escape(amount) + r"\s*USDT\s*$"))
        expect(loc("#payNetworkQ")).to_contain_text(re.compile(n + "|" + label, re.I))
        expect(loc("#timerDisplayQ")).to_have_text("00:12:00" if self.ttl == 720 else "00:00:03")
        check(self.page.evaluate("document.documentElement.scrollWidth <= innerWidth + 1"), "Horizontal overflow")
        if self.reselect:
            expect(loc("#reselectPaymentBtn")).to_be_visible()
        else:
            expect(loc("#reselectPaymentBtn")).to_be_hidden()
        qr = loc("#qrcode canvas")
        expect(qr).to_have_count(1)
        pixels = cv2.imdecode(np.frombuffer(qr.screenshot(), dtype=np.uint8), cv2.IMREAD_GRAYSCALE)
        pixels = cv2.copyMakeBorder(pixels, 32, 32, 32, 32, cv2.BORDER_CONSTANT, value=255)
        decoded = cv2.QRCodeDetector().detectAndDecode(pixels)[0]
        check(decoded == address(n), "QR screenshot did not decode to exact wallet address")
        self.copy("#copyAmountQBtn", amount)
        self.copy("#copyAddressBtn", address(n))

    def choose(self, target, *, reselect):
        loc = self.page.locator
        if reselect:
            loc("#reselectPaymentBtn").click()
        expect(loc("#selectionStage")).to_be_visible()
        expect(loc("#paymentStage")).to_be_hidden()
        expect(loc("#orderMoneyS")).to_have_text("367.90")
        expect(loc("#orderIdS")).to_have_text(ORDER_ID)
        expect(loc("#payBtn")).to_be_disabled()
        expect(loc("#currencySelect .dropdown-item")).to_have_count(1)
        loc("#currencySelect .select-trigger").click()
        loc('#currencySelect [data-value="USDT"]').click()
        expect(loc("#payBtn")).to_be_disabled()
        loc("#networkSelect .select-trigger").click()
        options = loc("#networkSelect .dropdown-item")
        check(options.evaluate_all("items => items.map(i => i.dataset.value)") ==
              [label for label, _ in NETWORKS.values()], "Missing or changed network choices")
        label, amount = NETWORKS[target]
        loc(f'#networkSelect [data-value="{label}"]').click()
        expect(loc("#payAmountCrypto")).to_have_text(amount + " USDT")
        expect(loc("#payBtn")).to_be_enabled()
        self.copy("#copyAmountBtn", amount)
        initial = (["info", "info"] if reselect else []) + ["info", "methods"]
        if not reselect:
            initial.insert(0, "info")
        self.verify(initial)
        self.update_to = target
        with self.page.expect_navigation(url=ORIGIN + PATH):
            loc("#payBtn").click()
        self.payment()
        self.verify(initial + ["update-order", "info", "info"])

    def terminal(self, status, prior_posts):
        self.status = status
        self.page.clock.run_for(5000)
        if status == 2:
            self.modal("#successModal")
            self.link("#returnBtn", FINAL)
            self.link("#txHashLink", TX)
        else:
            self.modal("#canceledModal")
            self.link("#canceledModal .return-btn", FINAL)
            expect(self.page.locator("#paymentStage")).to_be_hidden()
            expect(self.page.locator("#selectionStage")).to_be_hidden()
        self.page.clock.run_for(15000)
        self.verify(["info"] * (prior_posts + 1))

    def run(self, case):
        self.goto()
        if case == "reopened paid":
            self.modal("#successModal")
            self.link("#returnBtn", FINAL)
            self.verify(["info", "info"])
            return
        if case == "preview utilities":
            self.payment()
            loc = self.page.locator
            self.copy("#copyOrder", ORDER_ID)
            loc("#lang").click()
            loc('[data-lang="en"]').click()
            expect(loc("html")).to_have_attribute("lang", "en")
            expect(loc("#walletAddress")).to_have_text(address(self.network))
            loc("#help").click()
            expect(loc("#dialog")).to_be_visible()
            loc("#closeDialog").click()
            loc("#zoom").click()
            expect(loc("#dialog canvas")).to_be_visible()
            self.page.clock.run_for(3000)
            expect(loc("#dialog")).to_be_hidden()
            expect(loc("#paymentStage")).to_be_hidden()
            self.modal("#timeoutModal")
            self.verify(["info", "info"])
            return
        if case == "initial canceled":
            self.modal("#canceledModal")
            self.link("#canceledModal .return-btn", FINAL)
            self.page.clock.run_for(15000)
            self.verify(["info"])
            return
        if case == "initial selection":
            self.choose("Ethereum", reselect=False)
            return
        self.payment()
        self.verify(["info", "info"])
        if case == "reselect":
            self.choose("Tron", reselect=True)
        elif case == "late success":
            self.page.clock.run_for(3000)
            self.modal("#timeoutModal")
            self.link("#timeoutModal .return-btn", MERCHANT)
            self.verify(["info"] * 2)
            self.terminal(2, 2)
        else:
            self.page.clock.run_for(1000)
            expect(self.page.locator("#timerDisplayQ")).to_have_text("00:11:59")
            self.status = 5
            self.page.clock.run_for(4000)
            self.modal("#confirmingModal")
            self.verify(["info"] * 3)
            self.terminal(2 if case == "confirmed" else 4, 3)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("checkout", type=Path, help="Built directory containing official/ and langge/")
    parser.add_argument("--rendered", type=Path, help="Use a Go-rendered or deployed HTML response")
    args = parser.parse_args()
    official = args.checkout / "official"
    assets = official / "assets"
    files = {p.relative_to(assets).as_posix(): p.read_bytes() for p in assets.rglob("*") if p.is_file()}
    files["index.html"] = (args.rendered or official / "views/checkout.html").read_bytes()
    cases = [
        ("reselect", "BSC", 1366, {}),
        ("confirmed", "Tron", 390, {"reselect": False}),
        ("canceled", "Ethereum", 360, {}),
        ("late success", "Polygon", 412, {"ttl": 3}),
        ("initial canceled", "BSC", 390, {"status": 4}),
        ("initial selection", None, 390, {}),
        ("reopened paid", "BSC", 390, {"status": 2, "ttl": -12}),
        ("preview utilities", "BSC", 320, {"ttl": 3}),
    ]
    expect.set_options(timeout=2500)
    failures = 0
    # All requests are locally fulfilled or aborted. Fail closed even if a route is missed.
    for key in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"):
        os.environ[key] = "http://127.0.0.1:1"
    os.environ.update(NO_PROXY="", no_proxy="", PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD="1")
    with sync_playwright() as pw:
        browser = pw.chromium.launch(channel="chrome", headless=True, env=dict(os.environ), args=[
            "--disable-background-networking", "--disable-component-update", "--disable-sync",
            "--host-resolver-rules=MAP * ~NOTFOUND", "--disable-quic",
            "--proxy-server=http://127.0.0.1:1", "--proxy-bypass-list=<-loopback>",
        ])
        for case, network, width, extra in cases:
            name = f"{case} / {network or 'unselected'} / {width}px"
            s = Scenario(browser, files, network, width, **extra)
            try:
                s.run(case)
                print("PASS", name, s.posts, flush=True)
            except Exception as exc:
                failures += 1
                print("FAIL", name, s.posts, s.errors, str(exc)[:700], flush=True)
            finally:
                s.context.close()
        browser.close()
    print(f"{len(cases) - failures}/{len(cases)} passed (offline)")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.stdout.reconfigure(encoding="utf-8")
    sys.exit(main())
