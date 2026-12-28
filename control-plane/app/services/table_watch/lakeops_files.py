"""Files of lake tables in this installation's own storage, read through lakeops.

Only the lake writers have the keys of that storage. lakeops hands out files of the one table that is looked at,
to read and nothing else (``platform-go/internal/lake/serve.go``)."""
from __future__ import annotations

import io
from typing import Any, Optional

import httpx
from pyiceberg.io import FileIO, InputFile

from app.config import settings
from app.services.table_watch.sources import CannotRead

OFF = ("The copy is in the storage of this installation, and only the upkeep service (lakeops) can read it there. "
       "That service is switched off.")
SILENT = "The upkeep service (lakeops), which reads the copy, did not answer. We try again in a few minutes."


class LakeopsFiles(FileIO):
    def __init__(self, destination_id: Any, table: str):
        super().__init__({})
        self.destination_id, self.table = str(destination_id), table

    def new_input(self, location: str) -> "_File":
        return _File(self, location)

    def new_output(self, location: str) -> Any:
        raise PermissionError("the files of a copy are only read here")

    def delete(self, location: Any) -> None:
        raise PermissionError("the files of a copy are only read here")

    def read(self, location: str) -> bytes:
        if not settings.LAKEOPS_URL:
            raise CannotRead(OFF)
        try:
            answer = httpx.post(f"{settings.LAKEOPS_URL.rstrip('/')}/v1/lake/file", timeout=httpx.Timeout(125.0, connect=10.0),
                                json={"destination_id": self.destination_id, "table": self.table, "file": location},
                                headers={"X-Worker-Token": settings.WORKER_SHARED_SECRET})
        except httpx.HTTPError as exc:
            raise CannotRead(SILENT) from exc
        if answer.status_code == 200:
            return answer.content
        raise CannotRead(_said(answer) or f"The upkeep service (lakeops) could not read the copy (status {answer.status_code}).")


def _said(answer: httpx.Response) -> str:
    """lakeops answers in our own words, or not at all."""
    try:
        return str(answer.json().get("error") or "")[:300]
    except (ValueError, AttributeError):
        return ""


class _File(InputFile):
    def __init__(self, files: LakeopsFiles, location: str):
        super().__init__(location)
        self._files, self._held = files, None  # type: LakeopsFiles, Optional[bytes]

    def _bytes(self) -> bytes:
        if self._held is None:
            self._held = self._files.read(self.location)
        return self._held

    def __len__(self) -> int:
        return len(self._bytes())

    def exists(self) -> bool:
        return self._bytes() is not None

    def open(self, seekable: bool = True) -> Any:
        return io.BytesIO(self._bytes())
