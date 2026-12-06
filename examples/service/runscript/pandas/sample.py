from io import StringIO

import pandas as pd

orders = pd.read_csv(StringIO("region,amount\neast,20\nwest,7\neast,15\n"))
totals = orders.groupby("region")["amount"].sum().to_dict()
assert totals == {"east": 35, "west": 7}
print(totals)
