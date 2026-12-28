"""contract/routes.md is what the app really offers."""
import importlib.util
from pathlib import Path

ROOT = Path(__file__).resolve().parents[3]


def test_the_list_of_routes_is_complete():
    spec = importlib.util.spec_from_file_location("list_routes", ROOT / "scripts" / "list_routes.py")
    lister = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(lister)
    assert (ROOT / "contract" / "routes.md").read_text() == lister.text(), "run: APP_ENV=test python3 scripts/list_routes.py"
