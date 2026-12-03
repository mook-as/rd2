/**
 * Code signing support for Windows.
 */

import fs from 'fs';
import path from 'path';

import { Configuration as ElectronBuilderConfiguration } from 'app-builder-lib';
import { getSignToolPath } from 'app-builder-lib/out/toolsets/windows';
import { build } from 'electron-builder';
import merge from 'lodash/merge';
import yaml from 'yaml';

import { RecursiveReadWrite } from '@/pkg/rancher-desktop/utils/typeUtils';
import buildUtils from '@/scripts/lib/build-utils';
import { simpleSpawn } from '@/scripts/simple_process';
import { appArtifactName, rddArtifactName } from '@pkg/utils/releaseArtifacts';

/** signFileFn is a function that signs a single file. */
type signFileFn = (...filePath: string[]) => Promise<void>;

/** verifyFileFn checks if a given file has been signed already. */
type verifyFileFn = (filePath: string) => Promise<boolean>;

/**
 * Mandatory configuration for Windows.
 *
 * These values are hard-coded and will always be passed to electron-builder
 * when signing the installer.
 */
const REQUIRED_WINDOWS_CONFIG = {
  signtoolOptions: { signingHashAlgorithms: ['sha256'] },
};

/**
 * Default values for optional configuration for Windows.
 *
 * These are defaults that may be overridden (in electron-builder.yml).
 */
const DEFAULT_WINDOWS_CONFIG = {
  signtoolOptions: {
    certificateSha1:        '', // set via CSC_FINGERPRINT
    rfc3161TimeStampServer: 'http://timestamp.digicert.com',
  },
};

export async function sign(workDir: string, outDir: string, rddFiles: string[]): Promise<string[]> {
  const certFingerprint = process.env.CSC_FINGERPRINT ?? '';
  const certPassword = process.env.CSC_KEY_PASSWORD ?? '';

  if (certFingerprint.length < 1) {
    throw new Error(`CSC_FINGERPRINT environment variable not set; required to pick signing certificate.`);
  }

  // Sign individual files.  See https://github.com/electron-userland/electron-builder/issues/5968
  // We built this docker.exe, so we need to sign it

  const unpackedDir = path.join(workDir, 'unpacked');
  const configPath = path.join(unpackedDir, 'electron-builder.yml');
  const configText = await fs.promises.readFile(configPath, 'utf-8');
  const config = yaml.parse(configText) as RecursiveReadWrite<ElectronBuilderConfiguration>;

  buildUtils.checkArchiveArch(config.win?.artifactName, config.extraMetadata.version, 'win32');
  const rddSource = buildUtils.findStandaloneRdd(rddFiles, config.extraMetadata.version, 'win32');

  const signingConfigPath = path.join(unpackedDir, 'build', 'signing-config-win.yaml');
  const signingConfigText = await fs.promises.readFile(signingConfigPath, 'utf-8');
  const signingConfig: Record<string, string[]> = yaml.parse(signingConfigText);
  const versionedAppName = `${ config.productName } ${ config.extraMetadata.version }`;
  const winConfig = merge(
    {},
    DEFAULT_WINDOWS_CONFIG,
    config.win,
    REQUIRED_WINDOWS_CONFIG,
    { signtoolOptions: { certificateSha1: certFingerprint } },
  );

  const { path: toolPath } = await getSignToolPath(null, true);
  const toolArgs = [
    'sign',
    '/debug',
    '/sha1', certFingerprint,
    '/fd', 'SHA256',
    '/td', 'SHA256',
    '/tr', winConfig.signtoolOptions.rfc3161TimeStampServer,
    '/du', 'https://rancherdesktop.io',
    '/d', versionedAppName,
  ];

  if (certPassword.length > 0) {
    toolArgs.push('/p', certPassword);
  }

  const signFn: signFileFn = async(...fullPath) => {
    await simpleSpawn(toolPath, [...toolArgs, ...fullPath]);
  };
  const verifyFn: verifyFileFn = async(fullPath) => {
    try {
      await simpleSpawn(toolPath, ['verify', '/pa', fullPath], { stdio: 'ignore' });

      return true;
    } catch {
      return false;
    }
  };

  const filesToSign = new Set<string>();

  for await (const fullPath of findFilesToSign(unpackedDir, signingConfig, verifyFn)) {
    // Fail if a whitelisted file doesn't exist
    await fs.promises.access(fullPath);
    filesToSign.add(fullPath);
  }

  await signFn(...filesToSign);
  const signedInstaller = await buildAppx(unpackedDir, outDir, { ...config, win: winConfig });

  const rddDest = path.join(outDir, rddArtifactName(config.extraMetadata.version, 'win32', buildUtils.arch));

  if (path.resolve(rddSource) !== rddDest) {
    await fs.promises.copyFile(rddSource, rddDest, fs.constants.COPYFILE_FICLONE);
  }
  await signFn(rddDest);

  return [signedInstaller, rddDest];
}

/**
 * Find all the files that should be signed.
 * @param unpackedDir The directory holding the unpacked zip file.
 * @param signingConfig The signing config from electron-builder.yaml
 */
async function * findFilesToSign(
  unpackedDir: string,
  signingConfig: Record<string, string[]>,
  verifyFn: verifyFileFn = () => Promise.resolve(true),
): AsyncIterable<string> {
  /** toSign is the set of files that we want to sign. */
  const toSign = new Set<string>();
  /** toSkip is the set of files we are explicitly skipping signing. */
  const toSkip = new Set<string>();
  /** unexpectedFiles is the set of files we found that are not known. */
  const unexpectedFiles = new Set<string>();

  for (const [dir, files] of Object.entries(signingConfig)) {
    for (const file of files) {
      if (file.startsWith('!')) {
        toSkip.add(path.normalize(path.join(unpackedDir, dir, file.slice(1))));
      } else {
        toSign.add(path.normalize(path.join(unpackedDir, dir, file)));
      }
    }
  }

  for await (const childPath of findFiles(unpackedDir)) {
    if (!['.exe', '.dll', '.ps1'].includes(path.extname(childPath))) {
      continue;
    }
    const relPath = path.relative(unpackedDir, childPath);
    const signed = await verifyFn(childPath);

    if (toSign.has(childPath)) {
      if (signed) {
        console.log(`Warning: ${ relPath } already signed.`);
      }
      yield childPath;
    } else if (toSkip.has(childPath)) {
      if (signed) {
        console.log(`Unneeded exclusion of already-signed file ${ relPath }`);
      }
    } else {
      if (signed) {
        console.log(`Skipping already signed file ${ relPath }`);
      } else {
        unexpectedFiles.add(relPath);
      }
    }
  }

  if (unexpectedFiles.size > 0) {
    const message = [
      'Found unknown executable files:',
      ...Array.from(unexpectedFiles).map(f => ` - ${ f }`).sort(),
      'Please edit build/signing-config-win.yaml to add those files.',
    ];

    throw new Error(message.join('\n'));
  }
}

/**
 * Recursively yield all plain files in the given directory.
 */
async function * findFiles(dir: string): AsyncIterable<string> {
  for (const child of await fs.promises.readdir(dir, { withFileTypes: true })) {
    if (child.isDirectory()) {
      yield * findFiles(path.join(dir, child.name));
    } else if (child.isFile()) {
      yield path.normalize(path.join(dir, child.name));
    }
  }
}

/**
 * RequireProp ensures that the specified nested property path exists and is
 * non-nullable in the given type T.
 */
type RequireProp<T, Path extends readonly PropertyKey[]> =
  Path extends [infer Head, ...infer Tail extends PropertyKey[]]
    ? Head extends keyof T
      ? { [K in keyof T as K extends Head ? never : K]: T[K] } & {
        [K in Head]-?: RequireProp<NonNullable<T[Head]>, Tail>;
      }
      : T
    : T;

/**
 * AppXConfig represents the electron-builder configuration with the certificate
 * SHA defined.
 */
type AppXConfig = RequireProp<RecursiveReadWrite<ElectronBuilderConfiguration>,
  ['win', 'signtoolOptions', 'certificateSha1']>;

/**
 * Rebuild a signed .appx installer from the already-signed unpacked app.
 * @param unpackedDir Directory containing the already-signed, unpacked application.
 * @param outDir Directory to write the built installer.
 * @param config The electron-builder configuration.
 */
async function buildAppx(unpackedDir: string, outDir: string, config: AppXConfig): Promise<string> {
  const outFile = path.join(outDir, appArtifactName(config.extraMetadata.version, 'win32', buildUtils.arch, 'appx'));
  const signedConfig = structuredClone(config);

  // Unsigned package builds use fixed publisher metadata from
  // electron-builder.yml. For signed packages, remove those overrides so
  // electron-builder derives publisher metadata from the signing certificate.
  if (signedConfig.appx) {
    delete signedConfig.appx.publisher;
    delete signedConfig.appx.publisherDisplayName;
  }
  signedConfig.win = {
    ...signedConfig.win,
    target:       ['appx'],
    artifactName: path.basename(outFile),
  };

  await build({
    prepackaged: unpackedDir,
    publish:     'never',
    arm64:       buildUtils.arch === 'arm64',
    x64:         buildUtils.arch === 'x64',
    config:      {
      ...signedConfig as ElectronBuilderConfiguration,
      directories: { output: outDir },
    },
  });

  return outFile;
}
