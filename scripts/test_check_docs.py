"""Regression checks for portable relative documentation link resolution."""
from pathlib import Path
import tempfile
import unittest

from check_docs import check_documents


class DocumentationLinksTest(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.directory = Path(self.temporary.name)
        self.root = self.directory / "checkout" / "arbitrary-name"
        self.root.mkdir(parents=True)
        self.home = self.directory / "runner-home"
        self.home.mkdir()

    def document(self, content: str, relative: str = "README.md") -> Path:
        path = self.root / relative
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        return path

    def test_relocated_checkout_validates_relative_links_and_ignores_code_and_uris(self):
        self.document("usage guide", "docs/usage guide.md")
        self.document("guide", "docs/guide.md")
        self.document("[guide](../guide.md) [readme](../../README.md)", "docs/sub/page.md")
        self.document(
            "[guide](<docs/usage%20guide.md:12#section>)\n"
            "[sub](docs/sub/page.md:4:2)\n"
            "[root](.)\n"
            "[web](https://example.test) [mail](mailto:dev@example.test) [anchor](#section)\n"
            "Inline `[ignored](/etc/hosts)`\n"
            "```markdown\n"
            "[ignored](~/codespace/magicOrm/missing.md)\n"
            "```\n"
        )
        result = check_documents(self.root, self.home)
        self.assertEqual(result.failures, [])
        self.assertEqual(result.unavailable, {})
        self.assertEqual(result.checked, 5)

    def test_missing_checkout_file_cannot_fall_back_to_home(self):
        canonical = self.home / "codespace" / "magicOrm"
        canonical.mkdir(parents=True)
        (canonical / "missing.md").write_text("stale copy", encoding="utf-8")
        (self.root.parent / "missing.md").write_text("parent copy", encoding="utf-8")
        self.document("[missing](missing.md)")
        result = check_documents(self.root, self.home)
        self.assertEqual(len(result.failures), 1)
        self.assertIn("missing file", result.failures[0])

    def test_forbidden_absolute_home_and_file_uri_paths_fail(self):
        self.document(
            "[home](~/codespace/magicOrm/README.md)\n"
            "[tilde](~)\n"
            "[abs](/etc/hosts)\n"
            "[file](file:///tmp/README.md)\n"
            "[win](C:/magicOrm/README.md)\n"
            "[encoded](%7e/codespace/magicOrm/README.md)\n"
        )
        result = check_documents(self.root, self.home)
        self.assertEqual(result.checked, 0)
        self.assertEqual(len(result.failures), 6)
        for failure in result.failures:
            self.assertIn("absolute or home-rooted", failure)

    def test_escaping_repository_root_fails_and_vendor_is_excluded(self):
        self.document("[bad](missing.md)", "vendor/README.md")
        self.document("[bad](/abs.md)", ".git/README.md")
        (self.root.parent / "outside.md").write_text("outside", encoding="utf-8")
        self.document(
            "[escape](../../outside.md)\n"
            "[encoded](%2e%2e/%2e%2e/outside.md)\n",
            "docs/page.md",
        )
        result = check_documents(self.root, self.home)
        self.assertEqual(result.checked, 0)
        self.assertEqual(len(result.failures), 2)
        for failure in result.failures:
            self.assertIn("outside repository", failure)


if __name__ == "__main__":
    unittest.main()
