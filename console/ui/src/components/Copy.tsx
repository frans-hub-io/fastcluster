import { Button, Code, Stack } from '@mantine/core';
import { IconCheck, IconCopy } from '@tabler/icons-react';
import { useState } from 'react';

export function CopyButton({ value, label }: { value: string; label: string }) {
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle');
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(value);
      setState('copied');
    } catch {
      setState('failed');
    }
  };
  return (
    <Button variant="default" leftSection={state === 'copied' ? <IconCheck size={16} /> : <IconCopy size={16} />} onClick={() => void copy()} aria-live="polite">
      {state === 'copied' ? 'Copied' : state === 'failed' ? 'Copy failed. Select the text.' : label}
    </Button>
  );
}

export function CodeValue({ value, label, copyLabel, testId }: { value: string; label: string; copyLabel: string; testId?: string }) {
  return (
    <Stack gap={6} align="flex-start">
      <Code block className="fc-code" tabIndex={0} role="region" aria-label={label} data-testid={testId}>
        {value}
      </Code>
      <CopyButton value={value} label={copyLabel} />
    </Stack>
  );
}
