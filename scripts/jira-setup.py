#!/usr/bin/env python3
"""Answers the setup pages of a new Jira Data Center, as a person would in a browser: it follows the page that Jira opens, fills in its form and
sends it. For CI. Usage: jira-setup.py <address> <licence>"""
import html.parser, http.cookiejar, json, re, sys, time, urllib.error, urllib.parse, urllib.request

base, licence = sys.argv[1].rstrip("/"), sys.argv[2]
ANSWERS = {
    "setupOption": "classic", "databaseOption": "internal", "title": "Test", "mode": "private", "baseURL": base, "setupLicenseKey": licence,
    "username": "admin", "password": "admin", "confirm": "admin", "fullname": "Admin", "email": "admin@example.com", "noemail": "true",
}


class Forms(html.parser.HTMLParser):
    """The forms of a page: the address, and the fields with the values that a browser would send."""

    def __init__(self, page):
        super().__init__()
        self.forms, self.select, self.text, self.skip = [], None, [], 0
        self.feed(page)

    def handle_starttag(self, tag, attrs):
        a = dict(attrs)
        if tag == "form":
            self.forms.append({"action": a.get("action", ""), "id": a.get("id", ""), "fields": {}, "names": set()})
        self.skip += tag in ("script", "style")
        if not self.forms:
            return
        form, name = self.forms[-1], a.get("name")
        if tag in ("input", "textarea", "select") and name:
            form["names"].add(name)
        if tag == "select":
            self.select = name
        elif tag == "option" and self.select and ("selected" in a or self.select not in form["fields"]):
            form["fields"][self.select] = a.get("value", "")
        elif tag == "textarea" and name:
            form["fields"][name] = ""
        elif tag == "input" and name:
            kind = a.get("type", "text").lower()
            if kind in ("radio", "checkbox") and "checked" not in a or kind in ("button", "reset", "image"):
                return
            form["fields"][name] = a.get("value", "on" if kind == "checkbox" else "")

    def handle_endtag(self, tag):
        self.skip -= tag in ("script", "style")
        if tag == "select":
            self.select = None

    def handle_data(self, data):
        if not self.skip and data.strip():
            self.text.append(data.strip())


browser = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(http.cookiejar.CookieJar()))


def ask(url, fields=None):
    data = urllib.parse.urlencode(fields).encode() if fields is not None else None
    try:
        with browser.open(urllib.request.Request(url, data, {"X-Atlassian-Token": "no-check"}), timeout=600) as r:
            return r.status, r.url, r.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as e:
        return e.code, e.url, e.read().decode("utf-8", "replace")


def state():
    try:
        return json.loads(ask(base + "/status")[2]).get("state", "")
    except (OSError, ValueError):
        return ""


def words(page):
    return " ".join(Forms(page).text)[:1500]


def setup_form(page):
    """The form that asks something this script can answer, or that only wants to be sent on."""
    forms = [f for f in Forms(page).forms if "etup" in f["action"] + f["id"] or f["names"] & ANSWERS.keys()]
    return max(forms, key=lambda f: len(f["names"] & ANSWERS.keys()), default=None)


end, sent = time.monotonic() + 900, []
status, url, page = ask(base + "/")
while state() != "RUNNING":
    if time.monotonic() > end:
        sys.exit(f"Jira is '{state()}' after 15 minutes. The last page, {status} {url}: {words(page)}")
    form = setup_form(page) if status == 200 else None
    if form is None or "startup.jsp" in url:  # Jira still starts, or works on what it was given
        time.sleep(3)
        status, url, page = ask(base + "/")
        continue
    where = urllib.parse.urljoin(url, form["action"])
    fields = {**form["fields"], **{k: v for k, v in ANSWERS.items() if k in form["names"]}}
    print(f"{url}: sends {sorted(fields)} to {where}", flush=True)
    if sent.count(where) == 3:
        sys.exit(f"Jira asks for the same again: {words(page)}")
    sent.append(where)
    status, url, page = ask(where, fields)
    print(f"  {status} {url}", flush=True)
    if status >= 400:
        sys.exit(words(page))
print("Jira is RUNNING")
