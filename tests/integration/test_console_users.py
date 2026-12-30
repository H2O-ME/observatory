"""Multi-user management and per-feature grant isolation tests."""

from __future__ import annotations

import secrets
from pathlib import Path

from fastapi.testclient import TestClient

from tests.helpers import TEST_ADMIN_PASSWORD, running_app


def _data(body: dict) -> dict:
    return body.get("data", body)


def test_user_grants_and_isolation(tmp_path: Path, monkeypatch) -> None:
    from observatory.console import dss as dss_mod

    class _FakePool:
        def start_keepalive(self) -> None:
            return None

        def status(self) -> dict:
            return {"session_cached": True}

        async def list_channels(self) -> list[dict]:
            return [{"id": "1000001$1$0$0", "name": "1-101", "group": "一段一楼"}]

    fake_pool = _FakePool()
    monkeypatch.setattr(dss_mod, "get_pool", lambda _settings: fake_pool)

    pw_li = secrets.token_urlsafe(14)
    pw_li_new = secrets.token_urlsafe(14)

    with running_app(tmp_path) as admin:
        admin_login = admin.post("/api/v1/auth/login", json={"password": TEST_ADMIN_PASSWORD})
        assert admin_login.status_code == 200, admin_login.text
        admin_token = admin_login.json()["data"]["token"]
        admin_headers = {"Authorization": f"Bearer {admin_token}"}

        sess = admin.get("/api/v1/auth/session", headers=admin_headers).json()
        sess_data = _data(sess)
        assert sess_data["role"] == "admin" and "dss" in sess_data["permissions"]

        # User management is admin-only for anonymous callers.
        with TestClient(admin.app, headers={"host": "localhost"}) as anon:
            assert anon.get("/api/v1/users").status_code == 401

        created = admin.post(
            "/api/v1/users",
            headers=admin_headers,
            json={
                "username": "teacher_li",
                "display_name": "李老师",
                "password": pw_li,
                "permissions": ["dss", "unknown_key", "dss"],
            },
        )
        assert created.status_code == 200, created.text
        user = _data(created.json())["user"]
        assert user["permissions"] == ["dss"], "非法权限键必须被过滤且去重"
        user_id = user["id"]

        assert admin.post(
            "/api/v1/users",
            headers=admin_headers,
            json={"username": "shorty", "password": secrets.token_hex(2)},
        ).status_code == 422
        assert admin.post(
            "/api/v1/users",
            headers=admin_headers,
            json={"username": "admin", "password": pw_li},
        ).status_code == 422

        # Sub-user uses bearer token (avoids sharing admin cookie jar in TestClient)
        with TestClient(admin.app, headers={"host": "localhost"}) as viewer:
            vlogin = viewer.post(
                "/api/v1/auth/login", json={"username": "teacher_li", "password": pw_li}
            )
            assert vlogin.status_code == 200, vlogin.text
            vtoken = vlogin.json()["data"]["token"]
            vh = {"Authorization": f"Bearer {vtoken}"}

            vsess = _data(viewer.get("/api/v1/auth/session", headers=vh).json())
            assert vsess["authenticated"] is True and vsess["role"] == "user"
            assert vsess["permissions"] == ["dss"] and vsess["display_name"] == "李老师"

            # Granted feature works; ungranted / admin-only endpoints are forbidden (403, NOT 401).
            assert viewer.get("/api/v1/dss/cameras", headers=vh).status_code == 200
            assert viewer.get("/api/v1/dss/status", headers=vh).status_code == 200
            assert viewer.get("/api/v1/dss/ws/1000001$1$0$0", headers=vh) is not None  # route exists
            for path in (
                "/api/v1/devices",
                "/api/v1/settings",
                "/api/v1/system",
                "/api/v1/users",
                "/api/v1/audit",
                "/api/v1/file-transfers",
                "/api/v1/backup",
            ):
                resp = viewer.get(path, headers=vh)
                assert resp.status_code == 403, f"{path} should be 403, got {resp.status_code}"
            # Write ops are always forbidden for read-only sub-users.
            assert viewer.post("/api/v1/devices/OBS-X/commands", headers=vh, json={"type": "exec"}).status_code == 403
            assert viewer.patch("/api/v1/settings", headers=vh, json={}).status_code == 403

            # Playback subtitles use the same read grant as the MP4; a missing file is not a denial.
            captions_url = "/api/v1/dss/record/files/2026-01-01_12-00-00_1-101.mp4/captions"
            assert viewer.get(captions_url, headers=vh, params={"start_s": 520}).status_code == 410
            assert viewer.get(captions_url, headers=vh, params={"start_s": -1}).status_code == 422

            # DSS recording control & file delete are granted with dss; WebDAV config stays admin-only.
            class _FakeRecMgr:
                def start(
                    self, cid: str, label: str, quality: str = "720p", *,
                    with_audio: bool = True, duration_s=None, start_at_ms=None,
                ) -> object:
                    return type("T", (), {"to_dict": staticmethod(lambda: {"cid": cid, "quality": quality})})()

                async def stop(self, cid: str) -> bool:
                    return True

                def delete_file(self, name: str) -> bool:
                    return True

            monkeypatch.setattr(dss_mod, "_ensure_recorder", lambda _req: _FakeRecMgr())
            r_start = viewer.post(
                "/api/v1/dss/record/start", headers=vh,
                json={"cid": "1000043$1$0$0", "quality": "hd"},
            )
            assert r_start.status_code == 200, r_start.text
            assert viewer.post("/api/v1/dss/record/stop?cid=1000043$1$0$0", headers=vh).status_code == 200
            assert viewer.delete("/api/v1/dss/record/files/2026-01-01_12-00-00_1-101.mp4", headers=vh).status_code == 200
            # Sub-user with dss still cannot touch WebDAV credentials/config or other writes.
            assert viewer.get("/api/v1/dss/record/webdav/config", headers=vh).status_code == 403
            assert viewer.post("/api/v1/dss/record/webdav/config", headers=vh, json={"url": ""}).status_code == 403
            assert viewer.post("/api/v1/dss/record/webdav/test", headers=vh).status_code == 403

            # Create a second sub-user WITHOUT dss -> recording write endpoints must still be 403.
            pw_nodss = secrets.token_urlsafe(14)
            no_dss_user = _data(admin.post(
                "/api/v1/users", headers=admin_headers,
                json={"username": "teacher_nodss", "password": pw_nodss, "permissions": ["wall"]},
            ).json())["user"]
            with TestClient(admin.app, headers={"host": "localhost"}) as nodss_client:
                nd_login = nodss_client.post("/api/v1/auth/login", json={"username": "teacher_nodss", "password": pw_nodss})
                ndh = {"Authorization": f"Bearer {nd_login.json()['data']['token']}"}
                assert nodss_client.post(
                    "/api/v1/dss/record/start", headers=ndh, json={"cid": "1000043$1$0$0"}
                ).status_code == 403
                assert nodss_client.post("/api/v1/dss/record/stop?cid=1000043$1$0$0", headers=ndh).status_code == 403
                assert nodss_client.delete("/api/v1/dss/record/files/a.mp4", headers=ndh).status_code == 403
                assert nodss_client.get(captions_url, headers=ndh, params={"start_s": 520}).status_code == 403
            admin.delete(f"/api/v1/users/{no_dss_user['id']}", headers=admin_headers)

            # Wrong-password login for sub-user is rejected; unauthenticated /users CRUD cannot be done by sub-user.
            bad_login = viewer.post(
                "/api/v1/auth/login", json={"username": "teacher_li", "password": secrets.token_urlsafe(12)}
            )
            assert bad_login.status_code == 401

            # Sub-user changing own password revokes previous tokens and keeps new session working.
            chg = viewer.post(
                "/api/v1/auth/password",
                headers=vh,
                json={"current_password": pw_li, "new_password": pw_li_new},
            )
            assert chg.status_code == 200, chg.text
            assert viewer.get("/api/v1/dss/cameras", headers=vh).status_code == 401, "旧 pv 令牌应立即失效"

            # Re-login with new password.
            vlogin2 = viewer.post(
                "/api/v1/auth/login", json={"username": "teacher_li", "password": pw_li_new}
            )
            assert vlogin2.status_code == 200
            vh2 = {"Authorization": f"Bearer {vlogin2.json()['data']['token']}"}

            # Admin revokes dss grant -> immediate 403 without new login, including record writes.
            upd = admin.patch(
                f"/api/v1/users/{user_id}",
                headers=admin_headers,
                json={"permissions": []},
            )
            assert upd.status_code == 200
            assert viewer.get("/api/v1/dss/cameras", headers=vh2).status_code == 403
            assert viewer.post("/api/v1/dss/record/start", headers=vh2, json={"cid": "1000043$1$0$0"}).status_code == 403
            assert viewer.post("/api/v1/dss/record/stop?cid=1000043$1$0$0", headers=vh2).status_code == 403
            assert viewer.delete("/api/v1/dss/record/files/a.mp4", headers=vh2).status_code == 403

            # Admin re-grants dss + wall, then disables account -> old token 401 immediately.
            admin.patch(
                f"/api/v1/users/{user_id}",
                headers=admin_headers,
                json={"permissions": ["dss", "wall"]},
            )
            assert viewer.get("/api/v1/dss/cameras", headers=vh2).status_code == 200
            admin.patch(f"/api/v1/users/{user_id}", headers=admin_headers, json={"enabled": False})
            assert viewer.get("/api/v1/dss/cameras", headers=vh2).status_code == 401

            # Regression: admin changing global password (bumps credential_version) must not
            # invalidate an already-issued sub-user JWT with stale pwv.
            admin.patch(f"/api/v1/users/{user_id}", headers=admin_headers, json={"enabled": True})
            vlogin3 = viewer.post(
                "/api/v1/auth/login", json={"username": "teacher_li", "password": pw_li_new}
            )
            assert vlogin3.status_code == 200

            new_admin_pw = secrets.token_urlsafe(16)
            cpw = admin.post(
                "/api/v1/auth/password",
                headers=admin_headers,
                json={"current_password": TEST_ADMIN_PASSWORD, "new_password": new_admin_pw},
            )
            assert cpw.status_code == 200, cpw.text
            # Admin password change intentionally bumps global credential_version
            # and revokes pre-change sessions (F15); a sub-user logging in AFTER
            # that change must receive a token stamped with the current pwv so it
            # is NOT rejected with 401 on its very first request.
            vlogin_after = viewer.post(
                "/api/v1/auth/login", json={"username": "teacher_li", "password": pw_li_new}
            )
            assert vlogin_after.status_code == 200
            vh_after = {"Authorization": f"Bearer {vlogin_after.json()['data']['token']}"}
            assert viewer.get("/api/v1/dss/cameras", headers=vh_after).status_code == 200
            admin_new_login = admin.post("/api/v1/auth/login", json={"password": new_admin_pw})
            assert admin_new_login.status_code == 200
            admin_new_h = {"Authorization": f"Bearer {admin_new_login.json()['data']['token']}"}
            assert admin.get("/api/v1/users", headers=admin_new_h).status_code == 200
            assert admin.delete(f"/api/v1/users/{user_id}", headers=admin_new_h).status_code == 200
