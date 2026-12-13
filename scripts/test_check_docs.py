import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

CHECKER = Path(__file__).resolve().with_name("check_docs.py")
INTRO = '<a id="intro"></a>\n# '
EXAMPLE = '\n\n```go\nprintln("hello")\n```\n'


class CheckDocsTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.en = self.root / "docs/en"
        self.pt = self.root / "docs/pt-BR"
        self.pages = (self.en, self.pt)
        for folder, title in zip(self.pages, ["Guide", "Guia"]):
            folder.mkdir(parents=True)
            (folder / "guide.md").write_text(INTRO + title + EXAMPLE)
        self.readme = self.root / "README.md"
        self.readme.write_text("# Project\n\n[Guide](docs/en/guide.md#intro)\n")

    def check(self, error=None, base=None):
        command = [sys.executable, str(CHECKER)]
        if base:
            command.extend(["--base", base])
        result = subprocess.run(command, cwd=self.root, capture_output=True, text=True)
        output = result.stdout + result.stderr
        if error is None:
            self.assertEqual(result.returncode, 0, output)
        else:
            self.assertNotEqual(result.returncode, 0, output)
            self.assertNotIn("Traceback", output)
            self.assertIn(error, output)

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, text=True).strip()

    def commit(self):
        self.git("add", ".")
        self.git("commit", "-qm", "test: update docs")
        return self.git("rev-parse", "HEAD")

    def initial_commit(self):
        self.git("init", "-q", "-b", "main")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.org")
        self.git("config", "commit.gpgsign", "false")
        return self.commit()

    def test_translated_titles_and_local_links(self):
        for folder in self.pages:
            (folder / "links.md").write_text(INTRO + "Links\n\n[Read](guide.md#intro)\n")
        self.check()

    def test_inconsistent_heading_ids(self):
        (self.pt / "guide.md").write_text(INTRO.replace("intro", "other") + "Guia" + EXAMPLE)
        self.check("guide.md")

    def test_missing_or_duplicate_heading_ids_even_if_paired(self):
        self.readme.unlink()
        for heading in ["# ", INTRO + "A\n\n" + INTRO]:
            with self.subTest(heading=heading):
                for folder in self.pages:
                    (folder / "guide.md").write_text(heading + "B\n")
                self.check("guide.md")

    def test_examples_must_match(self):
        for example in [EXAMPLE.replace("hello", "olá"), "", EXAMPLE * 2, EXAMPLE.replace("go", "sh")]:
            with self.subTest(example=example):
                (self.pt / "guide.md").write_text(INTRO + "Guia" + example)
                self.check("guide.md")

    def test_links_and_headings_inside_examples_are_ignored(self):
        for folder in self.pages:
            (folder / "guide.md").write_text(
                INTRO + "Links\n\n`[link](missing.md)`\n~~~md\n# [link](missing.md)\n~~~\n"
            )
        self.check()

    def test_image_and_reference_links(self):
        for link in ["![image](missing.png)", "[ref][id]\n\n[id]: missing.md"]:
            with self.subTest(link=link):
                self.readme.write_text(link)
                self.check("README.md")

    def test_invalid_links(self):
        self.readme.write_text("[Read](docs/en/guide.md#missing)\n")
        self.check("README.md")
        self.readme.unlink()
        for link in ["missing.md", "#missing", "../../../outside.md"]:
            with self.subTest(link=link):
                (self.pt / "guide.md").write_text(INTRO + f"Guia\n\n[Read]({link})" + EXAMPLE)
                self.check("guide.md")

    def test_added_and_removed_nested_assets(self):
        for folder in self.pages:
            (folder / "img").mkdir()
            (folder / "img/icon.svg").touch()
            self.check("icon.svg" if folder == self.en else None)
        (self.en / "img/icon.svg").unlink()
        self.check("icon.svg")

    def test_symlinks_are_rejected_even_if_paired(self):
        for folder in self.pages:
            (folder / "alias.md").symlink_to("guide.md")
        self.check("alias.md")

    def test_one_sided_text_edit_against_base(self):
        base = self.initial_commit()
        (self.en / "guide.md").write_text(INTRO + "Updated guide" + EXAMPLE)
        self.commit()
        self.check("guide.md", base=base)

    def test_missing_base_fails_closed(self):
        self.initial_commit()
        self.check("absent-branch", base="absent-branch")

    def test_renames_must_agree_even_with_matching_final_trees(self):
        for folder in self.pages:
            (folder / "a.md").write_text(INTRO + "A\n")
            (folder / "b.md").write_text(INTRO + "B\n")
        base = self.initial_commit()
        for folder in self.pages:
            (folder / "a.md").rename(folder / "c.md")
            (folder / "b.md").rename(folder / "d.md")
        self.commit()
        self.check(base=base)
        (self.pt / "c.md").rename(self.pt / "tmp.md")
        (self.pt / "d.md").rename(self.pt / "c.md")
        (self.pt / "tmp.md").rename(self.pt / "d.md")
        self.commit()
        self.check(".md", base=base)

    def test_branch_changes_are_compared_from_common_ancestor(self):
        start = self.initial_commit()
        (self.pt / "guide.md").write_text(INTRO + "Guia atualizado" + EXAMPLE)
        base = self.commit()
        self.git("switch", "-q", "-c", "docs/change", start)
        (self.en / "guide.md").write_text(INTRO + "Updated guide" + EXAMPLE)
        self.commit()
        self.check("guide.md", base=base)
        for folder in self.pages:
            page = folder / "guide.md"
            page.write_text(page.read_text().replace("hello", "hi"))
        self.commit()
        self.check(base=base)


if __name__ == "__main__":
    unittest.main()
