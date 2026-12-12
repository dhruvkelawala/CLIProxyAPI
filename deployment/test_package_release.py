from pathlib import Path
import subprocess
import tempfile
import unittest

import package_release


class UpstreamBaseTests(unittest.TestCase):
    def test_reports_nearest_upstream_tag_not_fork_tag(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)

            def git(*arguments):
                subprocess.run(['git', '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', *arguments],
                               cwd=root, check=True, capture_output=True)

            git('init', '-q')
            for tag in ('v8.0.79', 'v8.1.23', 'sumo-v8.1.23-20261212.1'):
                git('commit', '-q', '--allow-empty', '-m', tag)
                git('tag', tag)
            self.assertEqual(package_release.upstream_base(root), 'v8.1.23')


if __name__ == '__main__':
    unittest.main()
