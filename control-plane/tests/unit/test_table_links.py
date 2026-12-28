"""Which links the names suggest, and when a missing row counts as missing."""
from datetime import datetime, timedelta, timezone

from app.services.table_watch import links
from app.services.table_watch.links import Link, Table

NOW = datetime(2026, 12, 26, tzinfo=timezone.utc)
TABLES = [Table("shop.customers", ["id"]), Table("shop.categories", ["category_id"]), Table("shop.orders", ["id"]),
          Table("shop.lines", ["order_id", "line"]), Table("crm.customers", ["id"])]


def test_links_are_guessed_from_names():
    got = links.guess(TABLES[2], ["id", "customer_id", "categoryId", "total", "paid", "uuid", "parent_id"], TABLES)
    assert got == [Link("shop.orders", ["customer_id"], "shop.customers", ["id"]),  # the table of the same schema
                   Link("shop.orders", ["categoryId"], "shop.categories", ["category_id"])]
    assert links.guess(TABLES[3], ["order_id", "line"], TABLES) == [Link("shop.lines", ["order_id"], "shop.orders", ["id"])]
    assert links.guess(TABLES[1], ["category_id"], TABLES) == [], "its own key points nowhere"
    assert links.guess(Table("x.a", ["id"]), ["customer_id"], TABLES) == [], "two tables could be meant"


def test_a_row_may_wait_for_the_row_it_points_at():
    hour = timedelta(hours=1)
    first = links.settle({}, {(7,): 3, (8,): 1}, hour, NOW)
    assert (first.rows, first.on_the_way, len(first.waiting)) == (0, 4, 2)
    later = links.settle(first.waiting, {(7,): 5, (9,): 2}, hour, NOW + hour)
    assert (later.rows, later.on_the_way, later.values) == (5, 2, [(7,)])  # 8 arrived, 9 is new
    assert set(later.waiting) == {links.mark((7,)), links.mark((9,))}
    assert links.settle({}, {(7,): 1}, timedelta(0), NOW).rows == 1
    assert links.wait_of(None) == timedelta(minutes=60) and links.wait_of(0) == timedelta(0)
