"""Exercise the session masker with synthetic events only."""

import copy
import json
from pathlib import Path
import tempfile
import unittest

from session_mask import find_risks, mask_event


class SessionMaskTests(unittest.TestCase):
    def assert_clean(self, event, **options):
        masked = mask_event(event, **options)
        self.assertEqual(find_risks(masked, **options), [])
        self.assertEqual(mask_event(masked, **options), masked)
        return masked

    def test_account_cookie_and_opaque_copies(self):
        uid = "00000000-1000-4103-b003-123456789abc"
        opaque = "gAAAAA" + "k" * 150
        event = {"input": json.dumps({"accountId": uid, "echo": opaque, "payment_id": uid}),
                 "output": [{"type": "encrypted_content", "encrypted_content": "hidden"},
                            {"text": "Cookie: session=private; other=private\nSet-Cookie: id=private; HttpOnly"}]}
        masked = self.assert_clean(event)
        obj = json.loads(masked["input"])
        self.assertEqual(obj["payment_id"], uid)
        self.assertNotEqual(obj["accountId"], uid)
        self.assertNotIn(opaque, obj["echo"])
        self.assertNotIn("hidden", str(masked))
        self.assertNotIn("private", str(masked))

    def test_system_paths_and_opaque_values(self):
        value = "/private/var/folders/ab/private-user-123/T/job"
        masked = self.assert_clean({"input": value})["input"]
        self.assertNotIn("private-user-123", masked)
        self.assertTrue(masked.endswith("/T/job"))

    def test_literal_across_embedded_json_and_utf8(self):
        text = 'check {"token": {"nested": "example"}, "result": "готово"}'
        options = {'literal_replacements': {'"token": {"nested": "example"}': '"token": "REDACTED_CREDENTIAL"'}}
        masked = self.assert_clean({"input": text}, **options)
        self.assertIn("готово", masked["input"])
        self.assertNotIn("example", masked["input"])
        self.assertIn("проверка", self.assert_clean({"input": '{"token": "foo", "text": "проверка"}'})["input"])

    def test_project_env_values_and_references(self):
        output = "\n".join((
            "POSTGRES_PASSWORD='synthetic db password'",
            'SHOP_DB_PASSWORD="synthetic\\\"shop"',
            "MOCK_DB_PASSWORD=fake-db",
            "SHOP_BUYER_TOKEN=synthetic-buyer",
            "SHOP_OPS_TOKEN=synthetic-ops",
            "MOCK_SERVICE_TOKEN=synthetic-service",
            "MOCK_TEST_TOKEN=synthetic-test#synthetic-suffix # fixture",
            'MOCK_WEBHOOK_SECRET="synthetic-webhook\nsynthetic-continuation"',
            'SHOP_API_FIXTURE_PASSWORD="$POSTGRES_PASSWORD"',
            'SHOP_OPS_FIXTURE_PASSWORD="${SHOP_DB_PASSWORD:-synthetic-fallback}"',
            "MOCK_WEBHOOK_URL=http://mock:8080/hooks",
            "SHOP_PORT=8080",
            "11 tests passed",
        ))
        self.assertEqual(find_risks({"output": output}), ["credential"])
        masked = self.assert_clean({"output": output})["output"]
        self.assertNotIn("synthetic", masked)
        self.assertIn("POSTGRES_PASSWORD='REDACTED_CREDENTIAL'", masked)
        self.assertIn('SHOP_DB_PASSWORD="REDACTED_CREDENTIAL"', masked)
        self.assertIn("MOCK_TEST_TOKEN=REDACTED_CREDENTIAL # fixture", masked)
        self.assertIn('SHOP_API_FIXTURE_PASSWORD="$POSTGRES_PASSWORD"', masked)
        self.assertIn('SHOP_OPS_FIXTURE_PASSWORD="${SHOP_DB_PASSWORD:-REDACTED_CREDENTIAL}"', masked)
        self.assertTrue(masked.endswith("MOCK_WEBHOOK_URL=http://mock:8080/hooks\nSHOP_PORT=8080\n11 tests passed"))

    def test_auth_headers_options_and_password_in_url(self):
        value = (
            "curl -H 'Authorization: Basic c3ludGhldGljIQ==' "
            "-H 'X-Api-Key: synthetic spaced key' --password 'fake pw' "
            "--url 'https://worker:synthetic%21@mock.example.org:8443/pay?mode=test&api_key=synthetic-query#status'\n"
            """curl -H 'Authorization: Digest username="dummy", response="synthetic digest"' http://mock\n"""
            'curl -H "Authorization: Bearer $SHOP_BUYER_TOKEN" http://mock\n'
            "> Proxy-Authorization: Bearer synthetic-proxy\n"
            "< HTTP/1.1 200 OK"
        )
        self.assertEqual(find_risks({"input": value}), ["api_key", "authorization", "credential", "url_password"])
        masked = self.assert_clean({"input": value})["input"]
        self.assertNotIn("synthetic", masked)
        self.assertNotIn("fake pw", masked)
        self.assertIn("Authorization: Basic REDACTED_AUTHORIZATION", masked)
        self.assertIn("Authorization: Digest REDACTED_AUTHORIZATION' http://mock", masked)
        self.assertIn("Authorization: Bearer $SHOP_BUYER_TOKEN", masked)
        self.assertIn(
            "https://worker:REDACTED_PASSWORD@mock.example.org:8443/pay?mode=test&api_key=REDACTED_API_KEY#status",
            masked,
        )
        self.assertTrue(masked.endswith("< HTTP/1.1 200 OK"))

    def test_structured_arguments_messages_and_attachments(self):
        event = {
            "content": [
                {"type": "input_text", "text": "Authorization: Bearer synthetic-auth"},
                {"type": "input_image", "image_url": "data:image/png;base64,c3ludGhldGlj"},
                {"type": "input_file", "file_data": "data:application/pdf;base64,ZmFrZS1wZGY="},
                {"type": "image", "data": "fakeImageData", "mimeType": "image/png"},
                {"type": "resource", "resource": {"text": "this remains", "mimeType": "text/plain"}},
                {"type": "audio", "data": "fakeAudioData"},
            ],
            "arguments": {
                "headers": {"Authorization": ["Bearer fake-normal", "Basic ZmFrZQ=="], "x-api-key": "fake-api"},
                "credentials": {"accessToken": "fake-access", "password": 783921, "enabled": False},
                "options": {"max_tokens": 400, "idempotency_key": "ac13-retry"},
                "request": {"headers": [["X-API-Key", "fake-pair"], ["X-Request-Id", "req-13"]]},
            },
        }
        before = copy.deepcopy(event)
        masked = self.assert_clean(event)
        self.assertEqual(event, before)
        self.assertEqual(masked["content"][1]["image_url"], "data:image/png;base64,REDACTED_ATTACHMENT")
        self.assertEqual(masked["content"][2]["file_data"], "data:application/pdf;base64,REDACTED_ATTACHMENT")
        self.assertEqual(masked["content"][3]["data"], "REDACTED_ATTACHMENT")
        self.assertEqual(masked["content"][4], event["content"][4])
        self.assertEqual(masked["content"][5]["data"], "REDACTED_ATTACHMENT")
        self.assertEqual(masked["arguments"]["headers"]["Authorization"], [
            "Bearer REDACTED_AUTHORIZATION", "Basic REDACTED_AUTHORIZATION",
        ])
        self.assertEqual(masked["arguments"]["credentials"], {
            "accessToken": "REDACTED_CREDENTIAL", "password": "REDACTED_CREDENTIAL", "enabled": False,
        })
        self.assertEqual(masked["arguments"]["options"], event["arguments"]["options"])
        self.assertEqual(masked["arguments"]["request"]["headers"], [
            ["X-API-Key", "REDACTED_API_KEY"], ["X-Request-Id", "req-13"],
        ])

    def test_nested_json_in_logs_preserves_values_and_order(self):
        document = (
            '{"cmd": "echo OK", "token": "synthetic-outer", "rate": 12.345678901234567890, '
            '"token": "synthetic-duplicate", "body": '
            + json.dumps(json.dumps({"apiKey": "synthetic-inner", "message": "проверка OK"}))
            + "}"
        )
        event = {"output": "request payload: " + document + "\nPASS"}
        masked = self.assert_clean(event)["output"]
        self.assertNotIn("synthetic", masked)
        self.assertIn("12.345678901234567890", masked)
        self.assertTrue(masked.startswith("request payload: "))
        self.assertTrue(masked.endswith("\nPASS"))
        pairs = json.loads(masked[len("request payload: "):-len("\nPASS")], object_pairs_hook=list)
        self.assertEqual([key for key, _ in pairs], ["cmd", "token", "rate", "token", "body"])
        self.assertEqual(pairs[1], ("token", "REDACTED_CREDENTIAL"))
        self.assertEqual(pairs[3], pairs[1])
        self.assertEqual(json.loads(dict(pairs)["body"]), {"apiKey": "REDACTED_API_KEY", "message": "проверка OK"})

    def test_git_personal_paths_and_provider_credentials(self):
        value = "\n".join((
            "commit 0123456789abcdef0123456789abcdef01234567",
            "Author: Synthetic Example <synthetic@author.example>",
            "Commit: Other Synthetic <synthetic@committer.example>",
            "author Synthetic Example <synthetic@localhost> 1800000000 +0000",
            'git config --global user.name "Synthetic Author"',
            "git commit --author='Synthetic Author <synthetic@author.example>' -m 'work'",
            "git@example.org:repo/project.git",
            "cd /Users/synthetic/project && pytest /home/synthetic/project",
            r"error in C:\Users\Synthetic Example\project\test.py",
            'ls "/home/${USER}/project"',
            "provider token sk-proj-SyntheticKey123456789012345",
        ))
        masked = self.assert_clean({"output": value, "extra": {
            "author": {"name": "Synthetic Example", "email": "synthetic@author.example", "date": "2026-01-01"},
        }})
        self.assertNotIn("synthetic", json.dumps(masked).lower())
        self.assertIn("commit 0123456789abcdef0123456789abcdef01234567", masked["output"])
        self.assertIn("git@example.org:repo/project.git", masked["output"])
        self.assertIn("pytest /home/REDACTED_USER/project", masked["output"])
        self.assertIn(r"C:\Users\REDACTED_USER\project\test.py", masked["output"])
        self.assertIn('ls "/home/${USER}/project"', masked["output"])
        self.assertIn("REDACTED_API_KEY", masked["output"])
        self.assertEqual(masked["extra"]["author"]["date"], "2026-01-01")

    def test_pem_does_not_consume_adjacent_test_output(self):
        value = (
            "run check\n-----BEGIN OPENSSH PRIVATE KEY-----\n"
            "c3ludGhldGlj\n-----END OPENSSH PRIVATE KEY-----\n\nPASS"
        )
        self.assertEqual(find_risks({"output": value}), ["private_key"])
        self.assertEqual(self.assert_clean({"output": value})["output"], "run check\nREDACTED_PRIVATE_KEY\n\nPASS")

    def test_reports_ambiguous_values_and_masks_malformed_text_fields(self):
        event = {
            "output": 'broken {"password": "synthetic-broken"\n-----BEGIN PRIVATE KEY-----\nincomplete',
            "other": {"token": {"custom": "would need manual review"}},
            "metadata": {"person@example.org": "some value"},
        }
        masked = mask_event(event)
        self.assertNotIn("synthetic-broken", masked["output"])
        self.assertIn("incomplete", masked["output"])
        self.assertEqual(find_risks(masked), ["email", "incomplete_private_key", "structured_secret"])

    def test_literals_are_optional_and_match_decoded_content(self):
        event = {"arguments": json.dumps({
            "command": 'echo "synthetic seed extended"; run café-fake',
            "cwd": "/synthetic/workspace/repo",
        }, ensure_ascii=True)}
        self.assertEqual(mask_event(event), event)
        replacements = {
            "synthetic seed": "MASKED_SHORT",
            "synthetic seed extended": "MASKED_LONG",
            "café-fake": "EXAMPLE",
            "/synthetic/workspace": "/workspace",
        }
        self.assertEqual(find_risks(event, literal_replacements=replacements), ["known_literal"])
        masked = self.assert_clean(event, literal_replacements=replacements)
        self.assertEqual(json.loads(masked["arguments"]), {
            "command": 'echo "MASKED_LONG"; run EXAMPLE', "cwd": "/workspace/repo",
        })

    def test_event_metadata_and_jsonl_sequence_are_preserved(self):
        uid = "12345678-9abc-4def-8123-456789abcdef"
        common = {"segment": 1, "timestamp": "2026-01-01T10:00:00Z"}
        tool = {"name": "exec_command", "namespace": "functions", "call_id": "call_" + uid}
        events = [
            dict(common, line=2, type="message", role="user", content=[{"text": "Проверь AC13"}]),
            dict(common, line=3, type="function_call", **tool, arguments='{"cmd":"MOCK_TEST_TOKEN=fake run"}'),
            dict(common, line=4, type="function_call_output", **tool, output="test failed"),
            dict(common, line=5, type="turn_aborted", turn_id=uid, reason="interrupted"),
            dict(common, line=2, type="agent_message", author="agent", recipient="main", content=[uid]),
            dict(common, line=3, type="message", role="assistant", phase="final", content=[
                {"text": f"PASS. payment_id=pay_{uid}"},
            ]),
        ]
        events[-2]["segment"] = events[-1]["segment"] = 2
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "masked.jsonl"
            path.write_text(
                "".join(json.dumps(self.assert_clean(event), ensure_ascii=False) + "\n" for event in events),
                encoding="utf-8",
            )
            result = [json.loads(row) for row in path.read_text(encoding="utf-8").splitlines()]
        self.assertEqual(result, [events[0], dict(events[1], arguments=result[1]["arguments"]), *events[2:]])
        self.assertEqual(json.loads(result[1]["arguments"])["cmd"], "MOCK_TEST_TOKEN=REDACTED_CREDENTIAL run")

    def test_rejects_invalid_input_without_sensitive_value_in_error(self):
        for operation in (mask_event, find_risks):
            with self.assertRaisesRegex(TypeError, "^Expected an exported JSON object$"):
                operation(["synthetic-value"])
            for replacements in ({"": "synthetic-value"}, {"demo": 123}):
                with self.assertRaisesRegex(ValueError, "^Literal replacements need "):
                    operation({}, literal_replacements=replacements)


if __name__ == "__main__":
    unittest.main()
