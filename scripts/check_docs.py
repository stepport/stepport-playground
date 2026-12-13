"""Check StepPort's bilingual Markdown conventions from the repository root."""

import argparse
import os
import re
import subprocess
import sys
from pathlib import Path
from typing import NamedTuple
from urllib.parse import unquote, urlsplit

EN = Path("docs/en")
PT = Path("docs/pt-BR")
ANCHOR = re.compile(r'<a id="([a-z][a-z0-9-]*)"></a>')
FENCE = re.compile(r" {0,3}(`{3,}|~{3,})(.*)")
HEADING = re.compile(r" {0,3}(#{1,6})(?:\s|$)")
# Inline links, images and reference definitions. Ignore titles after the URL.
LINK = re.compile(
    r"(?:\]\(\s*|^ {0,3}\[[^\]\n]+\]:\s*)(?:<([^>]+)>|((?:[^\s()]|\([^()]*\))+))",
    re.MULTILINE,
)


class Page(NamedTuple):
    headings: list[tuple[int, str | None]]
    examples: list[tuple[str, list[str]]]
    ids: set[str]
    links: list[str]


def git(*args):
    return subprocess.check_output(["git", *args], text=True)


def changes(base, root):
    """Run rename detection per language so Git cannot pair translations."""
    diff = git("diff", "--name-status", "-z", "-M", base, "--", str(root))
    fields = iter(diff.split("\0")[:-1])
    paths, renames = set(), {}
    for status in fields:
        path = Path(next(fields)).relative_to(root)
        paths.add(path)
        if status.startswith("R"):
            renames[path] = Path(next(fields)).relative_to(root)
            paths.add(renames[path])
    return paths, renames


def check_changes(base, errors):
    ancestor = git("merge-base", "--", base, "HEAD").strip()
    en, en_moves = changes(ancestor, EN)
    pt, pt_moves = changes(ancestor, PT)
    for path in sorted(en ^ pt):
        missing = PT if path in en else EN
        errors.append(f"{missing / path}: missing corresponding change since {ancestor[:12]}")
    # An edited translation may fall below Git's similarity threshold.
    for path in sorted(en_moves.keys() & pt_moves.keys()):
        if en_moves[path] != pt_moves[path]:
            errors.append(f"{path}: renamed to {EN / en_moves[path]} and {PT / pt_moves[path]}")


def inventory(root, errors):
    if root.parent.is_symlink() or root.is_symlink() or not root.is_dir():
        errors.append(f"{root}: expected a documentation directory")
        return set()
    files = set()
    for path in root.rglob("*"):
        if path.is_symlink():
            errors.append(f"{path}: symlinks are not allowed")
        elif path.is_file():
            files.add(path.relative_to(root))
    if not any(path.suffix == ".md" for path in files):
        errors.append(f"{root}: expected at least one Markdown file")
    return files


def read_page(path, errors):
    """Collect heading order, fenced examples and links outside code."""
    headings, examples, prose = [], [], []
    ids = set()
    fence = None
    previous = None
    lines = path.read_text(encoding="utf-8").splitlines()
    for number, line in enumerate(lines, 1):
        if fence:
            if re.fullmatch(rf" {{0,3}}{fence[0]}{{{len(fence)},}}[ \t]*", line):
                examples.append((language, lines[start:number - 1]))
                fence = None
            continue
        if match := FENCE.fullmatch(line):
            fence, language, start = match[1], match[2].strip(), number
            previous = None
            continue
        if match := HEADING.match(line):
            if previous is None and path.is_relative_to("docs"):
                errors.append(f"{path}:{number}: add a section ID before the heading")
            headings.append((len(match[1]), previous))
        anchor = ANCHOR.fullmatch(line.strip())
        previous = anchor[1] if anchor else None
        if previous:
            if previous in ids:
                errors.append(f"{path}:{number}: duplicate ID {previous}")
            ids.add(previous)
        prose.append(re.sub(r"(`+).*?\1", "", line))
    if fence:
        errors.append(f"{path}:{start}: unclosed code fence")
    links = [a or b for a, b in LINK.findall("\n".join(prose))]
    return Page(headings, examples, ids, links)


def check_link(source, href, pages):
    url = urlsplit(href)
    if url.scheme or url.netloc:
        return
    raw = unquote(url.path)
    root = Path.cwd()
    if raw:
        parent = root if raw.startswith("/") else root / source.parent
        target = Path(os.path.abspath(parent / raw.lstrip("/"))).relative_to(root)
    else:
        target = source
    if ".git" in target.parts or any(p.is_symlink() for p in (*reversed(target.parents), target)):
        raise ValueError("unsafe target")
    if not target.exists():
        raise ValueError("missing target")
    if url.fragment and (target not in pages or unquote(url.fragment) not in pages[target].ids):
        raise ValueError("missing section ID")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", help="compare changes since the merge base with this revision")
    args = parser.parse_args()
    errors = []
    en, pt = inventory(EN, errors), inventory(PT, errors)
    for path in sorted(en ^ pt):
        errors.append(f"{(PT if path in en else EN) / path}: missing translation")
    pages = {}
    for path in sorted(Path(".").glob("*.md")):
        if path.is_symlink():
            errors.append(f"{path}: symlinks are not allowed")
        else:
            pages[path] = read_page(path, errors)
    for path in sorted(en & pt):
        if path.suffix == ".md":
            for root in (EN, PT):
                pages[root / path] = read_page(root / path, errors)
            left, right = pages[EN / path], pages[PT / path]
            if left.headings != right.headings or left.ids != right.ids:
                errors.append(f"{path}: section IDs or heading levels differ")
            if left.examples != right.examples:
                errors.append(f"{path}: fenced code examples differ")
    for source, page in pages.items():
        for href in page.links:
            try:
                check_link(source, href, pages)
            except ValueError as error:
                errors.append(f"{source}: invalid link {href!r} ({error})")
    if args.base:
        try:
            check_changes(args.base, errors)
        except subprocess.CalledProcessError:
            errors.append(f"Cannot compare with {args.base!r}. Fetch both branches and their history.")
    for error in errors:
        print(error, file=sys.stderr)
    return bool(errors)


if __name__ == "__main__":
    sys.exit(main())
