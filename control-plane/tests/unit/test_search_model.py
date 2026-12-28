"""The settings of a vector store while its model changes: no key may reach another server."""
import pytest

from app.connectors import find, vectors
from app.services.platform import connect_settings as c, search_model as m

STORE = {"host": "db", "database": "d", "user": "u", "password": "p", "text_columns": "body", "embed_url": "https://a.example/v1",
         "embed_api_key": "old-key", "embed_model": "old", "embed_dimensions": 8}
KIND = find("destination", "pgvector")


def changed(**new):
    stored = c.seal(KIND, STORE)
    return stored, m.second_copy(KIND, stored, {"embed_model": "new", "embed_dimensions": 16, **new})


def test_the_saved_key_goes_only_to_the_server_it_was_entered_for():
    _, same = changed(embed_url=STORE["embed_url"])
    assert c.unseal(same)["next_embed_api_key"] == "old-key"
    for new in ({"embed_url": "https://b.example/v1"}, {"embed_url": "https://b.example/v1", "embed_api_key": c.HIDDEN},
                {"embed_url": STORE["embed_url"], "embed_auth": "api-key"}):
        assert "next_embed_api_key" not in changed(**new)[1]
    plain = c.unseal(changed(embed_url="https://b.example/v1", embed_api_key="new-key")[1])
    assert (plain["embed_api_key"], plain["next_embed_api_key"], plain["password"]) == ("old-key", "new-key", "p")


def test_the_copies_change_places_and_back():
    _, two = changed(embed_url="https://b.example/v1", embed_api_key="new-key")
    other = m.swapped(two)
    plain = c.unseal(other)
    assert (plain["embed_url"], plain["embed_api_key"], plain["embed_model"]) == ("https://b.example/v1", "new-key", "new")
    assert (plain["next_embed_url"], plain["next_embed_api_key"], plain["next_embed_model"]) == (STORE["embed_url"], "old-key", "old")
    assert plain["copy"] and "next_copy" not in plain and m.swapped(other) == two
    left = m.ended(other)
    assert not [k for k in left if k.startswith("next_")] and left["change_model"] is False and c.unseal(left)["embed_model"] == "new"
    # Without a key of its own, the new server does not get the old one.
    assert "embed_api_key" not in m.swapped(changed(embed_url="https://b.example/v1")[1])


def test_the_form_hides_what_the_change_sets_and_an_edit_keeps_it():
    assert not [f.key for f in c.offered(KIND).fields if f.key.startswith("next_") or f.key in ("copy", "change_model")]
    _, two = changed(embed_url="https://b.example/v1", embed_api_key="new-key")
    edited = c.seal(KIND, {"text_columns": "title, body"}, two)
    assert {k: v for k, v in edited.items() if k != "text_columns"} == {k: v for k, v in two.items() if k != "text_columns"}


@pytest.mark.parametrize("kind", vectors.READ_ONLY, ids=lambda k: k.connector_type)
def test_a_store_that_is_only_read_needs_no_embeddings(kind):
    keys = {f.key for f in kind.fields}
    assert not [k for k in keys if k.startswith(("embed", "next_", "rights"))] and keys & {"url", "host", "index"}


def test_what_counts_as_worse():
    from app.services.platform.search_quality import worse

    def run(found, documents, rank, questions=4):
        return {"questions": questions, "found": found, "found_documents": documents, "mean_reciprocal_rank": rank}

    now = run(3, 5, 0.6)
    for fine in (run(3, 5, 0.6), run(4, 6, 0.7), run(3, 5, 0.56)):
        assert worse({"now": now, "next": fine}) is None
    assert "only 2 instead of 3 questions" in worse({"now": now, "next": run(2, 6, 0.9)})
    assert "only 4 instead of 5 expected" in worse({"now": now, "next": run(3, 4, 0.9)})
    assert "later" in worse({"now": now, "next": run(3, 5, 0.5)})
    assert worse({"now": now, "next": run(3, 5, 0.6, questions=3)}) and worse({"now": now})
