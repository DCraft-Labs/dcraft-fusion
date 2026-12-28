"""Which address of a sign-in token may stand for a person of this installation."""
import pytest

from app.auth.oidc import extract_oidc_user_info


@pytest.mark.parametrize("claim, verified", [
    ({}, False), ({"email_verified": None}, False), ({"email_verified": False}, False), ({"email_verified": "false"}, False),
    ({"email_verified": ""}, False), ({"email_verified": "yes"}, False), ({"email_verified": 1}, False),
    ({"email_verified": True}, True), ({"email_verified": "true"}, True), ({"email_verified": "True"}, True),
])
def test_only_a_clear_yes_counts_as_verified(claim, verified):
    assert extract_oidc_user_info({"sub": "1", "email": "a@x.com", **claim})["email_verified"] is verified


def test_the_name_somebody_signs_in_with_is_no_address():
    info = extract_oidc_user_info({"sub": "1", "preferred_username": "boss@x.com", "email_verified": True})
    assert info["email"] == "" and info["username"] == "boss@x.com"


def test_an_address_that_is_no_text_is_none():
    assert extract_oidc_user_info({"sub": "1", "email": ["boss@x.com"], "email_verified": True})["email"] == ""
