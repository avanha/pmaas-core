# Run-hours per degree-day

Status: proposed, not started. Nothing here is built. Build it after the entity history and graphs spec
(`entity-history-and-graphs.md`), whose daily source, HVAC timeline and detail pages it extends.

## What it is

A number for each day that says how hard a heater (or cooler) had to work for how cold (or hot) it was outside:

    run-hours per degree-day = hours the HVAC heated that day / heating degree-days of that day

It is a proxy for how well a house holds its heat together with how well its heater delivers it. It is not an efficiency in
the physical sense: heater capacity and fuel are not known, so it says nothing about energy. It is a score to compare a
house against its own history, and one season, or one week, against another.

The cooling equivalent is cooling hours per cooling degree-day.

## Why not the setpoint gap

The first idea was to use the average indoor temperature, the average heat setpoint and the time heating. The gap between
the setpoint and the indoor temperature is a weak signal: a thermostat holds the temperature near the setpoint whether the
house is tight or leaky, so the gap stays small either way. What changes is how long the heat runs to hold it. The setpoint
is useful as the target of the degree-day count, and the time heating is the output.

The outdoor temperature is the most important input. Heating hours track how cold it was far more than they track the
house, so without it a long heating day only says that the day was cold.

## Degree-days

For a day, in the request's zone (a calendar day, as the daily source has it):

- Heating degree-days = the sum over the day of `max(base - outdoor, 0)`, in degrees times days, where outdoor is the
  outdoor temperature at each moment. With the daily average alone it is `max(base - average, 0)`, which is simpler but
  hides a day that was cold at night and warm at noon. Prefer the hourly form, which the history can give (see Data).
- Cooling degree-days = the same with `max(outdoor - base, 0)`.

The base is the temperature the house would stay at with no heating, which depends on the house. The usual fixed base is
18.3 C (65 F). Better for this purpose is the day's average heat setpoint, which is what the heater was trying to hold, so a
house kept at 21 C is compared with a 21 C target. Decision to make: a fixed base (comparable across houses and across
changes of setpoint, but ignores how warm it is kept) or the day's average setpoint (what was asked of the heater). The
second is closer to the idea; the first is the convention. Start with the setpoint, and show the base used.

A day with a setpoint that changed through it (eco mode, a schedule) uses the time-weighted average of the setpoint, or the
setpoint at each moment in the hourly form.

## Data

All of it is in the history already, with one exception to settle.

- Heating and cooling time per day: the daily source of the environment plugin has `heating_seconds` and `cooling_seconds`
  (columns added with the by-day chart), from the HVAC timeline, with the time offline or not known left out.
- Setpoints: `HeatSetpoint` and `CoolSetpoint` of the thermostat's history.
- Outdoor temperature: the `Temperature` of a thermometer that is marked as the outdoor one for the thermostat. The
  entities are wireless thermometers, in tables `wirelessthermometer_patio` and `wirelessthermometer_patio_sb`.

### The outdoor thermometer

At the cougar house there are now two outdoor thermometers, Patio and Patio SB, and Patio SB will replace Patio. As of
2026-12-28:

- Patio has 114,149 rows over 398 days, from 2025-11-23. It is the long history.
- Patio SB has 900 rows over 4 days, from 2026-12-25.
- The cougar hallway thermostat has 112 rows, from 2026-12-27, which is two days.

So the thermostat is the limit: there is almost no HVAC history yet, and the number will not mean much for a few weeks, and
not be seasonal for a year. The outdoor history is long enough for any of it.

For the replacement of Patio by Patio SB, the outdoor temperature of a day should be read from a list of sources in order
of preference, and not from one entity:

- A setting on the thermostat (or the page) names the outdoor thermometers, in order: Patio SB, then Patio.
- For each moment, use the first that has a reading within the hold limit (the push carry-forward of 75 minutes that the
  HVAC timeline uses), and fall back to the next. Where the two overlap, prefer the first and do not average them: they
  are in different places, and Patio SB is the one that is to stay.
- When Patio is removed it just has no recent rows and the fallback is never used. Its history stays, so the days before
  Patio SB had any rows are still measured, from Patio.
- Days before Patio SB can differ in bias from days after it (a different place and a different sun). The page should say
  which thermometer a day used, or at least make a change of source visible, such as a marker in the tooltip.

Open question: where the setting lives. The environment plugin's config is one place; a per-thermostat optional list of
entity names is the smallest change, and a thermostat with no list has no number.

## Sources

An environment data source `efficiency`, for a thermostat only (like `runtime`), that returns a row for each day of the
range, from the same query as the daily source:

- `heating_degree_days`, `cooling_degree_days`, in degree-days (C; the page converts as it does the temperature).
- `heating_run_hours_per_degree_day`, `cooling_run_hours_per_degree_day`.
- `base_temperature` the heating base used, and `outdoor_source` which thermometer (index into the list) the day used.

A day with fewer than a minimum of degree-days has no value, not a very large one: heating for one hour of a day with 0.2
degree-days is noise, and the ratio is unstable as the degree-days go to zero. Start with a minimum of 1 degree-day (C) and
show "—" below it. A day with too little of the day observed has no value either (the same rule as the heating share).

Cost: the daily source reads the history for temperature and setpoints; the efficiency source adds the outdoor thermometer's
hourly average and the thermostat's setpoint average per hour, which are both bucketed reads, and the HVAC timeline.

## The page

The "By day" table of a thermostat gets the heating figure as a column, and the chart of days gets a series, on its own
right axis (it is not a percent). Or, better, a small chart of its own below, since the unit is different from the rest:
the point is the trend across days, and a line with the heating degree-days as a faint bar behind it makes both visible. A
tooltip says "Heating: 2.1 h per degree-day (5 h 12 m over 2.5 degree-days, base 21 C, outdoor: Patio SB)".

Range: the same window as the rest of the page. A table for a short range, a chart for a long one, by the same switch.

## Caveats to keep on the page

- It is a proxy and not an efficiency. Wind, sun, doors and cooking change it, as do eco mode and setpoint schedules.
- Heater capacity is not known, so a house with a bigger heater looks better for the same house.
- A change of setpoint changes the base, and so the number: a house kept warmer is asked for more.
- Weather days with few degree-days are left out.
- It compares a house with itself. It should not be used to compare two houses.

## Steps

1. Choose the base (the setpoint or a fixed one) and where the list of outdoor thermometers is set. Decide with the user.
2. The degree-day calculation as a function over hourly series, in the environment plugin, with tests for the base, the
   minimum, a day with a gap, and the fallback from one thermometer to the next.
3. The `efficiency` source and its test.
4. The table column and the chart, with the unit conversion for the degree-days, and the legend and tooltip.
5. The spec of the entity history and graphs gets a line pointing here.
