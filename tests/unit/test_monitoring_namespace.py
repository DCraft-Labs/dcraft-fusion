"""Tests for K8S_NAMESPACE resolution in monitoring API."""
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "control-plane"))

from app.api.monitoring import _resolve_k8s_namespace


def test_env_var_takes_precedence(monkeypatch, tmp_path):
    ns_file = tmp_path / "namespace"
    ns_file.write_text("dcraft-local\n")
    monkeypatch.setenv("K8S_NAMESPACE", "custom-ns")
    assert _resolve_k8s_namespace(str(ns_file)) == "custom-ns"


def test_serviceaccount_namespace_default(monkeypatch, tmp_path):
    ns_file = tmp_path / "namespace"
    ns_file.write_text("dcraft-local\n")
    monkeypatch.delenv("K8S_NAMESPACE", raising=False)
    assert _resolve_k8s_namespace(str(ns_file)) == "dcraft-local"


def test_fallback_to_fusion(monkeypatch, tmp_path):
    monkeypatch.delenv("K8S_NAMESPACE", raising=False)
    assert _resolve_k8s_namespace(str(tmp_path / "missing")) == "fusion"
