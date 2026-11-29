-- The running total first enters the inclusive band at -2, at index 1.
update task_test_cases tc
set expected_blob_ref = '1'
from tasks t
where t.id = tc.task_id
  and t.slug = 'signal-stabilizer'
  and tc.kind = 'sample'
  and replace(tc.input_blob_ref, E'\r\n', E'\n') = E'[-2, 3]\n[5, -7, 1, 2]'
  and tc.expected_blob_ref = '2';

update tasks
set frontend_payload = jsonb_set(
        jsonb_set(
            jsonb_set(frontend_payload, '{examples,0,output}', '"1"'::jsonb, false),
            '{examples,0,explanation}',
            to_jsonb('The running totals are 5, -2, -1, and 1. At index 1, the total reaches the inclusive lower bound of -2.'::text),
            false
        ),
        '{testCases,0,expectedOutput}', '"1"'::jsonb, false
    ),
    updated_at = now()
where slug = 'signal-stabilizer'
  and frontend_payload #>> '{examples,0,input}' = 'band = [-2, 3], readings = [5, -7, 1, 2]'
  and frontend_payload #>> '{testCases,0,input}' = E'[-2, 3]\n[5, -7, 1, 2]';
