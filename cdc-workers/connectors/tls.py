"""The readers of this folder do not know the TLS settings of a source. One that needs TLS is refused:
otherwise its login and its rows would go in clear and nobody would be told."""
from typing import Any, Dict, Optional

NO_TLS = ("This source needs TLS, and this worker does not honour the TLS settings of a source. The Rust capture worker does: "
          "let it read the source (CAPTURE_FIRST_LOAD, and the snapshot mode transform_worker for a PostgreSQL destination), or switch TLS off for the source")


def needs_tls(enabled: Any, config: Optional[Dict[str, Any]]) -> bool:
    """As ``must_encrypt`` in control-plane/app/utils/db_tls.py. A mode that is not known counts as one that needs TLS."""
    mode = str((config or {}).get("ssl_mode") or "require").strip().lower().replace("_", "-")
    return bool(enabled) and mode not in ("disable", "disabled", "allow", "prefer", "preferred")
