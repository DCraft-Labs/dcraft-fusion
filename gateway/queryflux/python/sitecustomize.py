"""Python runs this file when QueryFlux starts it, before QueryFlux loads its SQL parser.

QueryFlux takes the star in count(*) for "every column", and then cannot say which columns a query
reads. Our setting onMissingSchema refuses such queries, and that must stay: with the other setting
policyd would not hear about a new column that nobody has checked. count(*) counts rows and reads no
column, so where QueryFlux lists the columns it becomes count(1), which gives the same number.
Without this file count(*) is refused; nothing more is allowed.
"""
import functools
import importlib

from sqlglot import exp

module = importlib.import_module("sqlglot.optimizer.qualify")
original = module.qualify


@functools.wraps(original)
def qualify(expression, *args, **kwargs):
    for count in expression.find_all(exp.Count):
        star = count.this
        # A star with a list (EXCLUDE, REPLACE) does read columns.
        if isinstance(star, exp.Star) and not any(star.args.values()) and not count.expressions:
            count.set("this", exp.Literal.number(1))
    return original(expression, *args, **kwargs)


module.qualify = qualify
