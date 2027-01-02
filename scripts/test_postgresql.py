"""Check PostgreSQL observations and cleanup without Docker or a running database."""

from email.message import Message
import io
import json
import subprocess
import unittest
from unittest.mock import Mock, patch
import uuid

import postgresql
from test_smoke import event, journal


class PostgreSQLTest(unittest.TestCase):
    def test_rejects_a_data_directory_outside_tmpfs(self):
        with patch("subprocess.run") as run:
            run.side_effect = [Mock(), Mock(stdout="/custom/data\n"), Mock(stdout="ext4\n"), Mock()]
            with self.assertRaisesRegex(ValueError, "tmpfs"):
                postgresql.run()
            self.assertEqual(run.call_args_list[1].kwargs["input"], "SHOW data_directory;\n")
            self.assertEqual(run.call_args_list[2].args[0][-5:], ["stat", "-f", "-c", "%T", "/custom/data"])
            self.assertEqual(run.call_args.args[0][-4:], ["down", "--volumes", "--rmi", "local"])

    def test_teardown_after_partial_start_or_failed_read(self):
        for failure in ("up", "exec"):
            with self.subTest(failure=failure), patch("subprocess.run") as run, \
                    patch("postgresql.verify", side_effect=lambda urls, token, query: query("SELECT 1")):
                def execute(command, **options):
                    if options.get("input") == "SHOW data_directory;\n":
                        return subprocess.CompletedProcess(command, 0, "/custom/data\n")
                    if "stat" in command:
                        return subprocess.CompletedProcess(command, 0, "tmpfs\n")
                    if failure in command:
                        raise subprocess.TimeoutExpired(command, options["timeout"])
                    return subprocess.CompletedProcess(command, 0, "127.0.0.1:8080")

                run.side_effect = execute
                with self.assertRaises(subprocess.TimeoutExpired):
                    postgresql.run()
                start = run.call_args_list[0].args[0]
                project = start[start.index("-p") + 1]
                self.assertRegex(project, r"^payments-[a-f0-9]{32}$")
                for call in run.call_args_list:
                    command = call.args[0]
                    self.assertEqual(command[command.index("-p") + 1], project)
                    self.assertGreater(call.kwargs["timeout"], 0)
                self.assertEqual(run.call_args.args[0][-4:], ["down", "--volumes", "--rmi", "local"])
                if failure == "exec":
                    read = run.call_args_list[-2]
                    self.assertIn("payment_reader", read.args[0])
                    self.assertNotIn("SELECT 1", " ".join(read.args[0]))
                    self.assertEqual(read.kwargs["stderr"], subprocess.PIPE)

    def test_reader_requires_every_field_and_order_for_the_whole_customer(self):
        customer = str(uuid.uuid4())
        first = {"id": "z", "amount": 1250, "status": "AUTHORIZED"}
        second = {"id": "a", "amount": 9999, "status": "DECLINED"}
        authorized = f"z|{customer}|1250|BRL|AUTHORIZED"
        declined = f"a|{customer}|9999|BRL|DECLINED"
        both = authorized + "\n" + declined
        query = Mock(return_value=both)
        postgresql.rows(query, customer, first, second)
        query.assert_called_once_with("SELECT id, customer_id, amount, currency, status "
                                      f"FROM playground.payment_creations WHERE customer_id = '{customer}' "
                                      "ORDER BY amount, id", "payment_reader")
        for output in ["", authorized, declined + "\n" + authorized, both + "\n" + declined,
                       both.replace("a|", "b|"), both.replace(customer, "other"),
                       both.replace("1250", "1251"), both.replace("BRL", "USD"),
                       both.replace("DECLINED", "AUTHORIZED")]:
            with self.subTest(output=output), self.assertRaisesRegex(ValueError, "creation"):
                postgresql.rows(Mock(return_value=output), customer, first, second)
        with self.assertRaises(subprocess.CalledProcessError):
            postgresql.rows(Mock(side_effect=subprocess.CalledProcessError(1, "psql")), customer)


class MixedDecisionTest(unittest.TestCase):
    def exercise(self, change=None):
        urls = {service: "http://" + service for service in ("playground", "customer", "bank", "notification")}
        calls = {service: [] for service in ("customer", "bank", "notification")}
        reads = {service: [] for service in ("customer", "bank", "postgres")}
        posts, records = [], []
        replies = {}
        writable = True

        def query(statement, role="payment_reader"):
            nonlocal writable
            if statement.startswith("SELECT has_table_privilege"):
                return "f"
            if role == "postgres":
                if statement.startswith("INSERT"):
                    seed, other = statement.split("'")[1:4:2]
                    records.append(f"{seed}|{other}|42|BRL|DECLINED")
                elif statement.startswith(("GRANT", "REVOKE")):
                    writable = statement.startswith("GRANT")
                return
            self.assertEqual(role, "payment_reader")
            customer = statement.split("'")[1]
            result = [row for row in records if row.split("|")[1] == customer]
            if len(posts) <= 5:
                reads["postgres"].append((len(posts), len(result)))
            result.sort(key=lambda row: (int(row.split("|")[2]), row.split("|")[0]))
            return "\n".join(result)

        def post(request, trace):
            body = json.loads(request.data)
            key = request.get_header("Idempotency-key")
            posts.append((body, key, trace))
            step = len(posts)
            self.customer = body["customerId"]

            def record(service, *args):
                entry = event(step, *args)
                entry["request"]["headers"]["X-Correlation-ID"] = trace
                calls[service].append(entry)

            if body["amount"] == 0:
                status, reply = 400, {"code": "INVALID_AMOUNT"}
            elif key in replies:
                original, status, reply = replies[key]
                if original != body:
                    status, reply = 409, {"code": "IDEMPOTENCY_CONFLICT"}
            else:
                record("customer", "GET", "/customers/" + self.customer, 200)
                record("bank", "POST", "/authorizations", 200, body)
                if writable:
                    decision = "DECLINED" if body["amount"] == 9999 else "AUTHORIZED"
                    status, reply = 201, dict(body, id=str(uuid.uuid4()), status=decision)
                    records.append(f"{reply['id']}|{self.customer}|{body['amount']}|BRL|{decision}")
                    if decision == "AUTHORIZED":
                        record("notification", "POST", "/notifications", 204, {"paymentId": reply["id"]})
                else:
                    status, reply = 503, {"code": "PAYMENT_STORAGE_UNAVAILABLE"}
                replies[key] = body, status, reply.copy()
            if change:
                change(step, reply, calls, records)
            return status, reply

        def respond(request, timeout):
            trace = request.get_header("X-correlation-id")
            method = request.get_method()
            if request.selector == "/__admin/mappings":
                status, reply = 201, {}
            elif request.selector == "/__admin/requests":
                events = calls[request.host]
                if request.host in reads and len(posts) <= 5:
                    reads[request.host].append((len(posts), len(events)))
                status, reply = 200, journal(*reversed(events))
            elif request.selector == "/payments" and method == "POST":
                status, reply = post(request, trace)
            elif method == "GET":
                status, reply = 200, [replies[posts[2][1]][2]]
            else:
                status, reply = (204 if method == "DELETE" else 200), {}
            response = io.BytesIO(json.dumps(reply).encode())
            response.status = status
            response.headers = Message()
            if trace:
                response.headers["X-Correlation-ID"] = trace
                if status == 201:
                    response.headers["Location"] = "/payments/" + reply["id"]
            return response

        with patch("postgresql.smoke_opener", return_value=Mock(open=respond)), \
                patch("postgresql.ThreadPoolExecutor") as pool, patch("postgresql.time.sleep"):
            pool.return_value.__enter__.return_value.map.side_effect = map
            postgresql.verify(urls, "token", query)
        for snapshots in reads.values():
            self.assertEqual(snapshots, [(0, 0), (1, 0), (2, 1), (3, 2), (4, 2), (5, 2)])
        return posts[:5]

    def test_two_keys_share_one_fresh_customer(self):
        customers = set()
        for _ in range(2):
            posts = self.exercise()
            customer = posts[0][0]["customerId"]
            customers.add(customer)
            self.assertNotEqual(customer, postgresql.CUSTOMER)
            self.assertEqual(uuid.UUID(customer).version, 4)
            key_a, key_b = posts[0][1], posts[2][1]
            self.assertTrue(key_a and key_b and key_a != key_b)
            self.assertEqual([key for _, key, _ in posts], [key_a, key_a, key_b, key_a, key_a])
            self.assertEqual(len({trace for _, _, trace in posts}), 5)
            self.assertEqual([body for body, _, _ in posts],
                             [{"customerId": customer, "currency": "BRL", "amount": amount}
                              for amount in (0, 1250, 9999, 1250, 9999)])
        self.assertEqual(len(customers), 2)

    def test_forbidden_calls_and_corrupt_results_fail_at_the_affected_step(self):
        for at, mutate, error in [
            (1, lambda p, c, r: r.append(f"extra|{self.customer}|1250|BRL|AUTHORIZED"), "creation"),
            (1, lambda p, c, r: c["customer"].append(event("extra", "GET", "/", 404)), "customer received"),
            (1, lambda p, c, r: c["bank"].append(event("extra", "POST", "/", 404)), "bank received"),
            (1, lambda p, c, r: c["notification"].append(event("extra", "POST", "/", 404)), "notification received"),
            (2, lambda p, c, r: c["customer"][0]["request"].update(url="/other"), "method or path"),
            (3, lambda p, c, r: p.update(id=r[1].split("|")[0]), "distinct DECLINED"),
            (3, lambda p, c, r: p.update(status="AUTHORIZED"), "distinct DECLINED"),
            (3, lambda p, c, r: c["bank"][1]["request"].update(body=c["bank"][0]["request"]["body"]), "JSON"),
            (4, lambda p, c, r: p.update(amount=9999), "Replay changed"),
            (4, lambda p, c, r: c["bank"][0].update(id="replacement"), "history was replaced"),
            (4, lambda p, c, r: r.pop(), "creation"),
            (5, lambda p, c, r: r.append(r[1]), "creation"),
            (5, lambda p, c, r: c["bank"].append(event("extra", "POST", "/", 404)), "bank received"),
            (5, lambda p, c, r: p.update(code="ALREADY_REFUNDED"), "idempotency conflict"),
            (7, lambda p, c, r: r.append(r[1]), "creation"),
        ]:
            def change(step, reply, calls, records):
                self.assertLessEqual(step, at)
                if step == at:
                    mutate(reply, calls, records)

            with self.subTest(at=at, error=error), self.assertRaisesRegex(ValueError, error):
                self.exercise(change)
