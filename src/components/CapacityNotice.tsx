import React, { FC, useCallback, useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Alert, AlertActionLink, HelperText, HelperTextItem } from '@patternfly/react-core';
import { CapacityVerdict, formatBytes } from '../utils/benchmark-types';
import { errorText } from '../utils/http';

/**
 * useCapacity runs the runner's free-space check (load) whenever key changes, and
 * again when refresh is called. key "" skips the check.
 */
export function useCapacity(
  key: string,
  load: () => Promise<CapacityVerdict>,
): { verdict: CapacityVerdict | null; loading: boolean; error: string | null; refresh: () => void } {
  const [verdict, setVerdict] = useState<CapacityVerdict | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [round, setRound] = useState(0);
  const refresh = useCallback(() => setRound((r) => r + 1), []);

  useEffect(() => {
    if (!key) return undefined;
    let current = true;
    // Wait a moment, so typing or stepping through sizes checks only the last one.
    const timer = window.setTimeout(() => {
      setLoading(true);
      load()
        .then((v) => {
          if (!current) return;
          setVerdict(v);
          setError(null);
        })
        .catch((err) => {
          if (!current) return;
          setVerdict(null);
          setError(errorText(err));
        })
        .finally(() => {
          if (current) setLoading(false);
        });
    }, 400);
    return () => {
      current = false;
      window.clearTimeout(timer);
    };
    // load is re-created on every render; key says when the inputs changed.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, round]);

  return { verdict, loading, error, refresh };
}

interface CapacityNoticeProps {
  verdict: CapacityVerdict | null;
  loading: boolean;
  error: string | null;
  onRefresh: () => void;
}

/**
 * CapacityNotice shows Ceph's free space before a run, and why the runner would
 * refuse it. Nothing for storage that isn't Ceph.
 */
const CapacityNotice: FC<CapacityNoticeProps> = ({ verdict, loading, error, onRefresh }) => {
  const { t } = useTranslation('plugin__oct-storage-bench');

  if (loading && !verdict) {
    return (
      <HelperText>
        <HelperTextItem>{t('Checking Ceph free space...')}</HelperTextItem>
      </HelperText>
    );
  }
  if (error) {
    return (
      <Alert variant="warning" isInline isPlain title={t('Could not check Ceph free space')}>
        {error}
      </Alert>
    );
  }
  if (!verdict) return null;

  // A refusal always says why, also when it isn't about Ceph (for example, the
  // StorageClasses could not be read).
  if (!verdict.ok) {
    return (
      <Alert
        variant="danger"
        isInline
        title={t('Not enough free space in Ceph to run this benchmark')}
        actionLinks={<AlertActionLink onClick={onRefresh}>{t('Check again')}</AlertActionLink>}
      >
        {verdict.reason}
      </Alert>
    );
  }
  if (!verdict.cephBacked) return null;
  const safe = formatBytes(verdict.safeBytes);
  const write = formatBytes(verdict.writeBytes);
  return (
    <Alert variant="info" isInline isPlain title={t('Ceph free space')}>
      {verdict.nearfullRatio
        ? t(
            '{{safe}} can be written before the fullest OSD reaches its nearfull ratio ({{nearfull}}). This run writes at most {{write}}.',
            { safe, nearfull: `${Math.round(verdict.nearfullRatio * 100)}%`, write },
          )
        : t('{{safe}} can be written before the fullest OSD reaches its nearfull ratio. This run writes at most {{write}}.', {
            safe,
            write,
          })}
      {verdict.note && <div>{verdict.note}</div>}
    </Alert>
  );
};

export default CapacityNotice;
