"""Check that SECURITY.md names the supported version and the API of the current release."""
import pathlib
import re
import unittest

ROOT = pathlib.Path(__file__).resolve().parent.parent

OLD = """\
I fix security problems only in the latest release. The current API is `v1alpha1`.

| Version | Supported |
| --- | --- |
| 0.4.x | Yes |
| 0.3.x and earlier | No |
"""

CURRENT = """\
I fix security problems only in the latest release. The current API is `v1beta1`.

| Version | Supported |
| --- | --- |
| 0.7.x | Yes |
| 0.6.x and earlier | No |
"""


def release():
    readme = (ROOT / "README.md").read_text()
    found = re.search(r"The current release is v(\d+)\.(\d+)\.\d+\.", readme)
    if found is None:
        raise AssertionError("README.md must say: The current release is vX.Y.Z.")
    return int(found.group(1)), int(found.group(2))


def storage_api():
    """Return the storage version of the CRDs. All CRDs must have the same one."""
    found = set()
    for path in sorted((ROOT / "config/crd/bases").glob("*.yaml")):
        name = None
        for line in path.read_text().splitlines():
            m = re.fullmatch(r"(?:  - |    )name: (v\w+)", line)
            if m:
                name = m.group(1)
            elif line == "    storage: true":
                found.add(name)
    if len(found) != 1 or None in found:
        raise AssertionError(f"the CRDs must have 1 storage version, not {found}")
    return found.pop()


def problems(text, major, minor, api):
    """Return each line of the supported versions that does not agree with the release."""
    rows = re.findall(r"^\| (\d+\.\d+\.x(?: and earlier)?) \| (Yes|No) \|$", text, re.MULTILINE)
    want = [(f"{major}.{minor}.x", "Yes")]
    if minor > 0:
        want.append((f"{major}.{minor - 1}.x and earlier", "No"))
        known = rows
    else:
        # The last minor version before a new major version is not known here.
        known = [row for row in rows if row[1] == "Yes"]
    result = []
    if known != want:
        result.append(f"the version rows are {known}, not {want}")
    apis = re.findall(r"The current API is `(v\w+)`\.", text)
    if apis != [api]:
        result.append(f"the current API is {apis}, not {[api]}")
    return result


class SecurityDoc(unittest.TestCase):
    def test_the_file_agrees_with_the_release(self):
        text = (ROOT / "SECURITY.md").read_text()
        self.assertEqual(problems(text, *release(), storage_api()), [])

    def test_a_correct_file_has_no_problem(self):
        self.assertEqual(problems(CURRENT, 0, 7, "v1beta1"), [])

    def test_an_old_file_has_two_problems(self):
        self.assertEqual(len(problems(OLD, 0, 7, "v1beta1")), 2)

    def test_an_old_version_is_a_problem(self):
        self.assertEqual(len(problems(CURRENT, 0, 8, "v1beta1")), 1)
        self.assertEqual(len(problems(CURRENT, 1, 0, "v1beta1")), 1)

    def test_a_second_supported_version_is_a_problem(self):
        text = CURRENT.replace("| 0.6.x and earlier | No |", "| 0.6.x | Yes |\n| 0.5.x and earlier | No |")
        self.assertEqual(len(problems(text, 0, 7, "v1beta1")), 1)

    def test_an_absent_table_or_api_is_a_problem(self):
        self.assertEqual(len(problems("", 0, 7, "v1beta1")), 2)


if __name__ == "__main__":
    unittest.main()
