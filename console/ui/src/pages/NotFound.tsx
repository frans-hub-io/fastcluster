import { EmptyState } from '@franshub/ui-shell';
import { Button } from '@mantine/core';
import { Link } from 'react-router';
import { PageHeader } from '../components/PageHeader';

export default function NotFoundPage() {
  return (
    <>
      <PageHeader title="Page not found" />
      <EmptyState
        title="There is nothing here"
        description="Check the address."
        action={
          <Button component={Link} to="/">
            Back to clusters
          </Button>
        }
      />
    </>
  );
}
