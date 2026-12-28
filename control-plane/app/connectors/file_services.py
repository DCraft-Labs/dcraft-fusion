"""Services that read scanned pages, pictures and recordings. The Go code is in internal/connect/docread."""
from typing import Any, Dict, List

from app.connectors.app_fields import every as _every
from app.connectors.spec import Field

AZURE = "Azure Document Intelligence"
CHAT = "OpenAI-compatible model"
_PICTURES = {"read_pictures": True}
_SPEECH = {"write_down_speech": True}

FILE_SERVICES: List[Field] = [
    Field(key="read_pictures", label="Read scanned pages and pictures with a service", kind="switch", default=False,
          help="The pictures are sent to the service you name, so they leave your system unless it is yours. Off: files without text are "
               "counted and marked. On: files that had no text are read once more. Each page costs a call."),
    Field(key="pictures_by", label="Service for pictures", kind="choice", choices=[CHAT, AZURE], default=CHAT, show_if=_PICTURES,
          help="Azure also keeps the rows of tables. The other kind is any server with /chat/completions and a model that sees pictures."),
    Field(key="pictures_url", label="Address of the service for pictures", address=True, required=True, show_if=_PICTURES,
          help="Such as https://name.cognitiveservices.azure.com, or https://name/v1"),
    Field(key="pictures_key", label="Key of the service for pictures", secret=True, show_if=_PICTURES, help="Leave empty for a server of your own without one."),
    Field(key="pictures_auth", label="How this key is sent", kind="choice", choices=["bearer", "api-key"], default="bearer",
          show_if={**_PICTURES, "pictures_by": CHAT}, help="api-key is for models in Azure."),
    Field(key="pictures_model", label="Model that reads pictures", show_if=_PICTURES,
          help="Empty means prebuilt-layout at Azure; prebuilt-read there costs less and knows no tables. Other services need a name here."),
    _every("pictures_pages", "Scanned pages per file, at most", 50, "At most 500. The pages after that are marked as not read.", _PICTURES),
    Field(key="recording_length", label="Read the length of audio and video", kind="switch", default=False,
          help="Every recording is downloaded for this. Its type and size are always listed."),
    Field(key="write_down_speech", label="Write down speech with a service", kind="switch", default=False,
          help="Recordings are sent to the service you name, so they leave your system unless it is yours. Tell the people who speak in them if your law asks for it."),
    Field(key="speech_url", label="Address of the service for speech", address=True, required=True, show_if=_SPEECH,
          help="Any server with /audio/transcriptions, such as https://name/v1"),
    Field(key="speech_key", label="Key of the service for speech", secret=True, show_if=_SPEECH, help="Leave empty for a server of your own without one."),
    Field(key="speech_auth", label="How the key for speech is sent", kind="choice", choices=["bearer", "api-key"], default="bearer", show_if=_SPEECH,
          help="api-key is for Azure."),
    Field(key="speech_model", label="Model that writes down speech", required=True, show_if=_SPEECH,
          help="The name that the service knows it by, such as whisper-1."),
    Field(key="speech_language", label="Language of the recordings", show_if=_SPEECH, help="Two letters, such as de. Empty: the service finds out."),
    Field(key="speech_times", label="Ask for times", kind="switch", default=True, show_if=_SPEECH,
          help="Puts the time before each part. Whisper models can do it. Switch it off for a model that refuses it."),
    _every("speech_most_mb", "Largest recording to send (MB)", 25, "What the service takes, at most 100. Raise the largest file to read as well.", _SPEECH),
    Field(key="allow_http", label="Allow these services without encryption", kind="switch", default=False, guards=True, help="Only inside your own network."),
]


def addresses(settings: Dict[str, Any]) -> Dict[str, str]:
    """Where a source sends its files, by what is sent. Only what is switched on."""
    on = lambda key: str(settings.get(key)).strip().lower() in ("true", "1", "yes", "on")  # noqa: E731
    out = {"pictures": settings.get("pictures_url") if on("read_pictures") else None,
           "speech": settings.get("speech_url") if on("write_down_speech") else None}
    return {what: str(url) for what, url in out.items() if url}
