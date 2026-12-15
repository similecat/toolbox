"""End-to-end tests for the Mineclaw Toolbox web blueprint, auth/CSRF, artifacts, and worker callbacks."""
import io
import os
import tempfile
import unittest

from werkzeug.security import generate_password_hash


class MineclawWebTestCase(unittest.TestCase):
    def setUp(self):
        self._tmpdir = tempfile.TemporaryDirectory()
        os.environ["TOOLBOX_DB_PATH"] = os.path.join(self._tmpdir.name, "test_toolbox.db")
        os.environ["TOOLBOX_INSECURE_COOKIES"] = "1"

        import db as job_db
        job_db.DB_PATH = os.environ["TOOLBOX_DB_PATH"]
        job_db._conn_local.conn = None
        job_db.init_db()

        import app as app_mod
        self.app_mod = app_mod
        self.app = app_mod.app
        self.app.config["TESTING"] = True
        self.client = self.app.test_client()

        # Seed two users (user1 admin, user2 non-admin)
        conn = job_db._get_conn()
        now = "2026-12-15T00:00:00"
        conn.execute(
            "INSERT OR IGNORE INTO users (email, password_hash, is_admin, created_at, updated_at) VALUES (?, ?, 1, ?, ?)",
            ("alice@example.com", generate_password_hash("password123"), now, now),
        )
        conn.execute(
            "INSERT OR IGNORE INTO users (email, password_hash, is_admin, created_at, updated_at) VALUES (?, ?, 0, ?, ?)",
            ("bob@example.com", generate_password_hash("password123"), now, now),
        )
        conn.commit()
        self.alice_id = conn.execute("SELECT id FROM users WHERE email = 'alice@example.com'").fetchone()["id"]
        self.bob_id = conn.execute("SELECT id FROM users WHERE email = 'bob@example.com'").fetchone()["id"]
        self.api_key = job_db.get_setting("api_key")

    def tearDown(self):
        import db as job_db
        if getattr(job_db._conn_local, "conn", None) is not None:
            job_db._conn_local.conn.close()
            job_db._conn_local.conn = None
        self._tmpdir.cleanup()

    def _login(self, client, email: str) -> str:
        res = client.post("/login", data={"email": email, "password": "password123"}, follow_redirects=False)
        self.assertIn(res.status_code, (302, 200))
        with client.session_transaction() as sess:
            tok = sess.get("_csrf_token")
            if not tok:
                sess["_csrf_token"] = "test-csrf-token"
                tok = "test-csrf-token"
            return tok

    def test_auth_csrf_page_and_index_card(self):
        # Unauthenticated requests rejected
        self.assertEqual(self.client.get("/mineclaw").status_code, 302)
        self.assertEqual(self.client.get("/api/mineclaw/status").status_code, 401)

        csrf = self._login(self.client, "alice@example.com")
        # Portal renders and index has Mineclaw card
        page = self.client.get("/mineclaw")
        self.assertEqual(page.status_code, 200)
        self.assertIn(b"Mineclaw", page.data)

        idx = self.client.get("/")
        self.assertEqual(idx.status_code, 200)
        self.assertIn(b"/mineclaw", idx.data)

        # Missing CSRF rejected on mutation
        res_no_csrf = self.client.post("/api/mineclaw/chat", json={"message": "hi"})
        self.assertEqual(res_no_csrf.status_code, 403)

        # Status returns offline when no mineclaw worker registered
        st = self.client.get("/api/mineclaw/status")
        self.assertEqual(st.status_code, 200)
        self.assertFalse(st.get_json()["online"])

        # Relay call with CSRF when no worker online returns 503 (or 502 if relay unreachable)
        res_offline = self.client.post(
            "/api/mineclaw/chat",
            json={"message": "hello"},
            headers={"X-CSRF-Token": csrf},
        )
        self.assertIn(res_offline.status_code, (502, 503))

    def test_artifact_upload_download_and_user_isolation(self):
        alice_client = self.app.test_client()
        bob_client = self.app.test_client()
        alice_csrf = self._login(alice_client, "alice@example.com")
        self._login(bob_client, "bob@example.com")

        # Alice uploads a PDF
        up = alice_client.post(
            "/api/mineclaw/artifacts",
            data={"file": (io.BytesIO(b"%PDF-1.4 hello"), "report.pdf")},
            headers={"X-CSRF-Token": alice_csrf},
            content_type="multipart/form-data",
        )
        self.assertEqual(up.status_code, 201)
        art_id = up.get_json()["artifact"]["id"]

        # Alice can download with safe headers
        dl = alice_client.get(f"/api/mineclaw/artifacts/{art_id}")
        self.assertEqual(dl.status_code, 200)
        self.assertEqual(dl.data, b"%PDF-1.4 hello")
        self.assertEqual(dl.headers.get("X-Content-Type-Options"), "nosniff")
        self.assertIn("attachment", dl.headers.get("Content-Disposition", ""))

        # Bob cannot download Alice's artifact
        bob_dl = bob_client.get(f"/api/mineclaw/artifacts/{art_id}")
        self.assertEqual(bob_dl.status_code, 403)

    def test_worker_registration_notify_and_artifact_bridge(self):
        # Unregistered worker rejected
        bad = self.client.post(
            "/api/mineclaw/worker/notify",
            json={"user_id": self.alice_id, "title": "Alert"},
            headers={"X-API-Key": self.api_key},
        )
        self.assertIn(bad.status_code, (401, 403, 428))

        # Register a mineclaw worker via Service Discovery
        reg = self.client.post(
            "/api/services/register",
            json={
                "worker_id": "mc-test-1",
                "worker_name": "Mineclaw Test",
                "service_type": "mineclaw",
                "service_version": "1.0.0",
                "endpoints": [],
            },
            headers={"X-API-Key": self.api_key},
        )
        self.assertEqual(reg.status_code, 200)
        lease = reg.get_json()["worker_lease_token"]
        worker_headers = {
            "X-API-Key": self.api_key,
            "X-Worker-Id": "mc-test-1",
            "X-Worker-Lease": lease,
        }

        # Worker pushes a notification for Alice
        ntf = self.client.post(
            "/api/mineclaw/worker/notify",
            json={"user_id": self.alice_id, "title": "NVDA BUY!", "body": "Signal flipped", "urgent": True},
            headers=worker_headers,
        )
        self.assertEqual(ntf.status_code, 201)

        # Worker uploads an artifact for Alice
        wup = self.client.post(
            "/api/mineclaw/worker/artifacts",
            data={"user_id": str(self.alice_id), "file": (io.BytesIO(b"chapter 1"), "novel.md")},
            headers=worker_headers,
            content_type="multipart/form-data",
        )
        self.assertEqual(wup.status_code, 201)
        art_id = wup.get_json()["artifact"]["id"]

        # Worker downloads artifact back
        wdl = self.client.get(f"/api/mineclaw/worker/artifacts/{art_id}", headers=worker_headers)
        self.assertEqual(wdl.status_code, 200)
        self.assertEqual(wdl.data, b"chapter 1")

        # Alice sees the notification, Bob does not
        alice_client = self.app.test_client()
        bob_client = self.app.test_client()
        alice_csrf = self._login(alice_client, "alice@example.com")
        self._login(bob_client, "bob@example.com")

        an = alice_client.get("/api/mineclaw/notifications").get_json()
        self.assertEqual(an["unread_count"], 1)
        self.assertEqual(an["notifications"][0]["title"], "NVDA BUY!")

        bn = bob_client.get("/api/mineclaw/notifications").get_json()
        self.assertEqual(len(bn["notifications"]), 0)

        # Mark all read
        mr = alice_client.post("/api/mineclaw/notifications/read-all", headers={"X-CSRF-Token": alice_csrf})
        self.assertEqual(mr.status_code, 200)
        self.assertEqual(alice_client.get("/api/mineclaw/notifications").get_json()["unread_count"], 0)


if __name__ == "__main__":
    unittest.main()
